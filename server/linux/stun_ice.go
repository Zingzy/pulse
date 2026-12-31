package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// stunHeaderSize is the fixed 20-byte RFC 5389 STUN header length.
	stunHeaderSize = 20

	// stunMagicCookie is the fixed RFC 5389 §6 magic cookie (0x2112A442).
	stunMagicCookie uint32 = 0x2112A442

	stunTypeBindingRequest       uint16 = 0x0001
	stunTypeBindingSuccessResp   uint16 = 0x0101
	stunTypeBindingErrorResp     uint16 = 0x0111
	stunAttrMappedAddress        uint16 = 0x0001
	stunAttrXORMappedAddress     uint16 = 0x0020
	stunAttrXORMappedAddressAlt  uint16 = 0x8020
	stunFamilyIPv4               byte   = 0x01
	stunFamilyIPv6               byte   = 0x02

	// DefaultSTUNTimeout bounds parallel STUN NAT discovery so startup and doctor stay crisp.
	DefaultSTUNTimeout = 800 * time.Millisecond

	// DefaultNATKeepaliveInterval refreshes router UDP pinholes before typical 30-60s NAT expiry.
	DefaultNATKeepaliveInterval = 20 * time.Second

	// DefaultPunchProbeCount is the number of STUN Binding probes sent during simultaneous hole-punching.
	DefaultPunchProbeCount = 5

	// DefaultPunchProbeInterval spaces hole-punch probes across simultaneous NAT traversal windows.
	DefaultPunchProbeInterval = 20 * time.Millisecond

	stunRetryAfter      = 250 * time.Millisecond
	maxDeferredQUICPkts = 32
)

// DefaultSTUNServers lists two independent public STUN edges used to classify Cone vs Symmetric NAT.
var DefaultSTUNServers = []string{
	"stun.cloudflare.com:3478",
	"stun.l.google.com:19302",
}

// NATType classifies the discovered UDP NAT mapping behavior (RFC 4787).
type NATType string

const (
	NATTypeOpen                NATType = "open"
	NATTypeEndpointIndependent NATType = "endpoint-independent"
	NATTypeSymmetric           NATType = "symmetric"
	NATTypeLocalOnly           NATType = "local-only"
)

// STUNProbeResult holds the outcome of one STUN Binding probe against a single server.
type STUNProbeResult struct {
	Server     string
	MappedAddr string
	RTTMs      float64
	Err        error
}

// NATDiscoveryResult summarizes external reflexive addressing and NAT classification.
type NATDiscoveryResult struct {
	PublicAddr    string            `json:"publicAddr,omitempty"`
	NATType       NATType           `json:"natType"`
	STUNRTTMs     float64           `json:"stunRttMs,omitempty"`
	PrimaryServer string            `json:"-"`
	ServerResults []STUNProbeResult `json:"-"`
	DiscoveredAt  time.Time         `json:"-"`
}

// StunDemuxStats exposes lock-free counters for STUN/QUIC shared-socket telemetry.
type StunDemuxStats struct {
	STUNPacketsIn        uint64
	STUNRequestsReplied  uint64
	STUNResponsesMatched uint64
	PunchProbesSent      uint64
	KeepalivesSent       uint64
}

type stunTxID [12]byte

type stunResponse struct {
	mappedAddr *net.UDPAddr
	fromAddr   net.Addr
	receivedAt time.Time
	err        error
}

type deferredPacket struct {
	data []byte
	addr net.Addr
}

// isSTUNPacket applies the RFC 7983 demultiplexing check: first two bits == 00 (bytes 0..3)
// and RFC 5389 magic cookie 0x2112A442 at bytes 4..7. QUIC headers always have bit 6 set (>= 0x40),
// so non-STUN traffic fails the second check immediately with zero allocations.
func isSTUNPacket(b []byte) bool {
	return len(b) >= stunHeaderSize && (b[0]&0xC0) == 0 && binary.BigEndian.Uint32(b[4:8]) == stunMagicCookie
}

func newSTUNTxID() stunTxID {
	var id stunTxID
	_, _ = rand.Read(id[:])
	return id
}

// encodeSTUNBindingRequest builds a 20-byte RFC 5389 STUN Binding Request.
func encodeSTUNBindingRequest(txID stunTxID) [stunHeaderSize]byte {
	var pkt [stunHeaderSize]byte
	binary.BigEndian.PutUint16(pkt[0:2], stunTypeBindingRequest)
	binary.BigEndian.PutUint16(pkt[2:4], 0)
	binary.BigEndian.PutUint32(pkt[4:8], stunMagicCookie)
	copy(pkt[8:20], txID[:])
	return pkt
}

// encodeSTUNBindingResponse builds an RFC 5389 STUN Binding Success Response carrying
// an XOR-MAPPED-ADDRESS attribute for both IPv4 and IPv6 peers.
func encodeSTUNBindingResponse(txID stunTxID, addr *net.UDPAddr) ([]byte, error) {
	if addr == nil || addr.IP == nil {
		return nil, errors.New("stun: nil UDP address")
	}
	if addr.Port < 0 || addr.Port > 65535 {
		return nil, fmt.Errorf("stun: invalid port %d", addr.Port)
	}

	var cookieBytes [4]byte
	binary.BigEndian.PutUint32(cookieBytes[:], stunMagicCookie)
	xPort := uint16(addr.Port) ^ uint16(stunMagicCookie>>16)

	if ip4 := addr.IP.To4(); ip4 != nil {
		// 20-byte header + 4-byte attr header + 8-byte IPv4 XOR-MAPPED-ADDRESS = 32 bytes.
		pkt := make([]byte, stunHeaderSize+12)
		binary.BigEndian.PutUint16(pkt[0:2], stunTypeBindingSuccessResp)
		binary.BigEndian.PutUint16(pkt[2:4], 12)
		binary.BigEndian.PutUint32(pkt[4:8], stunMagicCookie)
		copy(pkt[8:20], txID[:])

		binary.BigEndian.PutUint16(pkt[20:22], stunAttrXORMappedAddress)
		binary.BigEndian.PutUint16(pkt[22:24], 8)
		pkt[24] = 0
		pkt[25] = stunFamilyIPv4
		binary.BigEndian.PutUint16(pkt[26:28], xPort)
		for i := range 4 {
			pkt[28+i] = ip4[i] ^ cookieBytes[i]
		}
		return pkt, nil
	}

	ip16 := addr.IP.To16()
	if ip16 == nil {
		return nil, errors.New("stun: unsupported IP address")
	}
	// 20-byte header + 4-byte attr header + 20-byte IPv6 XOR-MAPPED-ADDRESS = 44 bytes.
	pkt := make([]byte, stunHeaderSize+24)
	binary.BigEndian.PutUint16(pkt[0:2], stunTypeBindingSuccessResp)
	binary.BigEndian.PutUint16(pkt[2:4], 24)
	binary.BigEndian.PutUint32(pkt[4:8], stunMagicCookie)
	copy(pkt[8:20], txID[:])

	binary.BigEndian.PutUint16(pkt[20:22], stunAttrXORMappedAddress)
	binary.BigEndian.PutUint16(pkt[22:24], 20)
	pkt[24] = 0
	pkt[25] = stunFamilyIPv6
	binary.BigEndian.PutUint16(pkt[26:28], xPort)
	for i := range 4 {
		pkt[28+i] = ip16[i] ^ cookieBytes[i]
	}
	for i := range 12 {
		pkt[32+i] = ip16[4+i] ^ txID[i]
	}
	return pkt, nil
}

// encodeSTUNBindingResponseMapped builds a STUN Binding Success Response with a legacy
// MAPPED-ADDRESS attribute (RFC 5389 §15.1), primarily for fallback verification.
func encodeSTUNBindingResponseMapped(txID stunTxID, addr *net.UDPAddr) ([]byte, error) {
	if addr == nil || addr.IP == nil {
		return nil, errors.New("stun: nil UDP address")
	}
	if addr.Port < 0 || addr.Port > 65535 {
		return nil, fmt.Errorf("stun: invalid port %d", addr.Port)
	}
	if ip4 := addr.IP.To4(); ip4 != nil {
		pkt := make([]byte, stunHeaderSize+12)
		binary.BigEndian.PutUint16(pkt[0:2], stunTypeBindingSuccessResp)
		binary.BigEndian.PutUint16(pkt[2:4], 12)
		binary.BigEndian.PutUint32(pkt[4:8], stunMagicCookie)
		copy(pkt[8:20], txID[:])

		binary.BigEndian.PutUint16(pkt[20:22], stunAttrMappedAddress)
		binary.BigEndian.PutUint16(pkt[22:24], 8)
		pkt[24] = 0
		pkt[25] = stunFamilyIPv4
		binary.BigEndian.PutUint16(pkt[26:28], uint16(addr.Port))
		copy(pkt[28:32], ip4)
		return pkt, nil
	}
	ip16 := addr.IP.To16()
	if ip16 == nil {
		return nil, errors.New("stun: unsupported IP address")
	}
	pkt := make([]byte, stunHeaderSize+24)
	binary.BigEndian.PutUint16(pkt[0:2], stunTypeBindingSuccessResp)
	binary.BigEndian.PutUint16(pkt[2:4], 24)
	binary.BigEndian.PutUint32(pkt[4:8], stunMagicCookie)
	copy(pkt[8:20], txID[:])

	binary.BigEndian.PutUint16(pkt[20:22], stunAttrMappedAddress)
	binary.BigEndian.PutUint16(pkt[22:24], 20)
	pkt[24] = 0
	pkt[25] = stunFamilyIPv6
	binary.BigEndian.PutUint16(pkt[26:28], uint16(addr.Port))
	copy(pkt[28:44], ip16)
	return pkt, nil
}

// parseSTUNMessage validates an RFC 5389 STUN packet and extracts message type, txID, and
// any XOR-MAPPED-ADDRESS (preferred) or MAPPED-ADDRESS reflexive address.
func parseSTUNMessage(pkt []byte) (msgType uint16, txID stunTxID, mapped *net.UDPAddr, err error) {
	if !isSTUNPacket(pkt) {
		return 0, stunTxID{}, nil, errors.New("stun: invalid header or magic cookie")
	}
	msgType = binary.BigEndian.Uint16(pkt[0:2])
	msgLen := int(binary.BigEndian.Uint16(pkt[2:4]))
	if msgLen%4 != 0 || stunHeaderSize+msgLen > len(pkt) {
		return 0, stunTxID{}, nil, fmt.Errorf("stun: invalid message length %d for packet len %d", msgLen, len(pkt))
	}
	copy(txID[:], pkt[8:20])

	var xorAddr *net.UDPAddr
	var plainAddr *net.UDPAddr

	pos := stunHeaderSize
	end := stunHeaderSize + msgLen
	for pos+4 <= end {
		attrType := binary.BigEndian.Uint16(pkt[pos : pos+2])
		attrLen := int(binary.BigEndian.Uint16(pkt[pos+2 : pos+4]))
		pos += 4
		if pos+attrLen > end {
			return 0, stunTxID{}, nil, errors.New("stun: truncated attribute")
		}
		val := pkt[pos : pos+attrLen]
		switch attrType {
		case stunAttrXORMappedAddress, stunAttrXORMappedAddressAlt:
			if parsed, pErr := parseSTUNAddressAttr(val, true, pkt[4:20]); pErr == nil {
				xorAddr = parsed
			}
		case stunAttrMappedAddress:
			if parsed, pErr := parseSTUNAddressAttr(val, false, nil); pErr == nil {
				plainAddr = parsed
			}
		}
		padded := (attrLen + 3) &^ 3
		pos += padded
	}

	if xorAddr != nil {
		mapped = xorAddr
	} else {
		mapped = plainAddr
	}
	return msgType, txID, mapped, nil
}

func parseSTUNAddressAttr(val []byte, xor bool, xorMask []byte) (*net.UDPAddr, error) {
	if len(val) < 8 {
		return nil, errors.New("stun: address attribute too short")
	}
	family := val[1]
	port := binary.BigEndian.Uint16(val[2:4])
	if xor {
		port ^= uint16(stunMagicCookie >> 16)
	}
	switch family {
	case stunFamilyIPv4:
		ip := make(net.IP, net.IPv4len)
		copy(ip, val[4:8])
		if xor {
			for i := range net.IPv4len {
				ip[i] ^= xorMask[i]
			}
		}
		return &net.UDPAddr{IP: ip, Port: int(port)}, nil
	case stunFamilyIPv6:
		if len(val) < 20 {
			return nil, errors.New("stun: IPv6 address attribute too short")
		}
		ip := make(net.IP, net.IPv6len)
		copy(ip, val[4:20])
		if xor {
			for i := range net.IPv6len {
				ip[i] ^= xorMask[i]
			}
		}
		return &net.UDPAddr{IP: ip, Port: int(port)}, nil
	default:
		return nil, fmt.Errorf("stun: unknown address family 0x%02x", family)
	}
}

// StunDemuxConn wraps a net.PacketConn shared with quic-go, transparently demultiplexing
// RFC 5389 STUN packets on the same UDP socket while passing QUIC packets straight through
// with zero allocations and zero locks on the hot path.
type StunDemuxConn struct {
	inner net.PacketConn

	externalReader   atomic.Bool
	standaloneActive atomic.Bool
	hasDeferred      atomic.Bool

	standalonePumpMu sync.Mutex
	pumpWakeMu       sync.Mutex

	deferredMu sync.Mutex
	deferred   []deferredPacket

	pendingMu sync.Mutex
	pending   map[stunTxID]chan stunResponse

	closeOnce sync.Once
	closedCh  chan struct{}

	stunPacketsIn        atomic.Uint64
	stunRequestsReplied  atomic.Uint64
	stunResponsesMatched atomic.Uint64
	punchProbesSent      atomic.Uint64
	keepalivesSent       atomic.Uint64
}

var _ net.PacketConn = (*StunDemuxConn)(nil)

// NewStunDemuxConn wraps inner in a zero-overhead RFC 7983 STUN/QUIC demultiplexer.
func NewStunDemuxConn(inner net.PacketConn) *StunDemuxConn {
	return &StunDemuxConn{
		inner:    inner,
		pending:  make(map[stunTxID]chan stunResponse),
		closedCh: make(chan struct{}),
	}
}

// MarkManagedByQUIC informs StunDemuxConn that quic-go owns the ReadFrom loop, so STUN
// discovery never starts a competing reader or touches underlying socket read deadlines.
func (d *StunDemuxConn) MarkManagedByQUIC() {
	d.externalReader.Store(true)
	d.wakeStandalonePump()
}

// Inner returns the wrapped net.PacketConn.
func (d *StunDemuxConn) Inner() net.PacketConn {
	return d.inner
}

// Stats returns lock-free STUN/QUIC demultiplexing counters.
func (d *StunDemuxConn) Stats() StunDemuxStats {
	return StunDemuxStats{
		STUNPacketsIn:        d.stunPacketsIn.Load(),
		STUNRequestsReplied:  d.stunRequestsReplied.Load(),
		STUNResponsesMatched: d.stunResponsesMatched.Load(),
		PunchProbesSent:      d.punchProbesSent.Load(),
		KeepalivesSent:       d.keepalivesSent.Load(),
	}
}

// SetReadBuffer delegates UDP receive buffer tuning to the underlying socket when supported.
func (d *StunDemuxConn) SetReadBuffer(bytes int) error {
	if c, ok := d.inner.(interface{ SetReadBuffer(int) error }); ok {
		return c.SetReadBuffer(bytes)
	}
	return nil
}

// SetWriteBuffer delegates UDP send buffer tuning to the underlying socket when supported.
func (d *StunDemuxConn) SetWriteBuffer(bytes int) error {
	if c, ok := d.inner.(interface{ SetWriteBuffer(int) error }); ok {
		return c.SetWriteBuffer(bytes)
	}
	return nil
}

// ReadFrom passes QUIC packets straight through with zero allocations and intercepts RFC 5389
// STUN traffic in-place.
func (d *StunDemuxConn) ReadFrom(b []byte) (int, net.Addr, error) {
	if !d.externalReader.Load() {
		d.externalReader.Store(true)
	}
	if d.standaloneActive.Load() {
		d.wakeStandalonePump()
		d.standalonePumpMu.Lock()
		d.standalonePumpMu.Unlock()
	}
	if d.hasDeferred.Load() {
		if pkt, ok := d.popDeferred(); ok {
			n := copy(b, pkt.data)
			return n, pkt.addr, nil
		}
	}
	for {
		n, addr, err := d.inner.ReadFrom(b)
		if err != nil {
			return n, addr, err
		}
		if n >= stunHeaderSize && (b[0]&0xC0) == 0 && binary.BigEndian.Uint32(b[4:8]) == stunMagicCookie {
			d.handleSTUNPacket(b[:n], addr)
			continue
		}
		return n, addr, nil
	}
}

// WriteTo writes b to addr via the underlying PacketConn.
func (d *StunDemuxConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	return d.inner.WriteTo(b, addr)
}

// Close closes the underlying PacketConn and unblocks any pending STUN discovery or keepalive.
func (d *StunDemuxConn) Close() error {
	var err error
	d.closeOnce.Do(func() {
		close(d.closedCh)
		err = d.inner.Close()
	})
	return err
}

// LocalAddr returns the local network address of the underlying PacketConn.
func (d *StunDemuxConn) LocalAddr() net.Addr {
	return d.inner.LocalAddr()
}

// SetDeadline delegates to the underlying PacketConn.
func (d *StunDemuxConn) SetDeadline(t time.Time) error {
	return d.inner.SetDeadline(t)
}

// SetReadDeadline delegates to the underlying PacketConn.
func (d *StunDemuxConn) SetReadDeadline(t time.Time) error {
	return d.inner.SetReadDeadline(t)
}

// SetWriteDeadline delegates to the underlying PacketConn.
func (d *StunDemuxConn) SetWriteDeadline(t time.Time) error {
	return d.inner.SetWriteDeadline(t)
}

func (d *StunDemuxConn) pushDeferred(data []byte, addr net.Addr) {
	cp := make([]byte, len(data))
	copy(cp, data)
	d.deferredMu.Lock()
	if len(d.deferred) < maxDeferredQUICPkts {
		d.deferred = append(d.deferred, deferredPacket{data: cp, addr: addr})
		d.hasDeferred.Store(true)
	}
	d.deferredMu.Unlock()
}

func (d *StunDemuxConn) popDeferred() (deferredPacket, bool) {
	d.deferredMu.Lock()
	defer d.deferredMu.Unlock()
	if len(d.deferred) == 0 {
		d.hasDeferred.Store(false)
		return deferredPacket{}, false
	}
	pkt := d.deferred[0]
	d.deferred = d.deferred[1:]
	if len(d.deferred) == 0 {
		d.deferred = nil
		d.hasDeferred.Store(false)
	}
	return pkt, true
}

func (d *StunDemuxConn) handleSTUNPacket(pkt []byte, from net.Addr) {
	d.stunPacketsIn.Add(1)
	msgType, txID, mapped, err := parseSTUNMessage(pkt)
	if err != nil {
		return
	}

	switch msgType {
	case stunTypeBindingRequest:
		udpFrom, ok := from.(*net.UDPAddr)
		if !ok || udpFrom == nil {
			return
		}
		resp, encErr := encodeSTUNBindingResponse(txID, udpFrom)
		if encErr != nil {
			return
		}
		if _, wErr := d.inner.WriteTo(resp, udpFrom); wErr == nil {
			d.stunRequestsReplied.Add(1)
		}

	case stunTypeBindingSuccessResp:
		d.pendingMu.Lock()
		ch, ok := d.pending[txID]
		if ok {
			delete(d.pending, txID)
		}
		d.pendingMu.Unlock()
		if ok {
			d.stunResponsesMatched.Add(1)
			select {
			case ch <- stunResponse{mappedAddr: mapped, fromAddr: from, receivedAt: time.Now()}:
			default:
			}
		}

	case stunTypeBindingErrorResp:
		d.pendingMu.Lock()
		ch, ok := d.pending[txID]
		if ok {
			delete(d.pending, txID)
		}
		d.pendingMu.Unlock()
		if ok {
			select {
			case ch <- stunResponse{fromAddr: from, receivedAt: time.Now(), err: errors.New("stun: binding error response")}:
			default:
			}
		}
	}
}

func (d *StunDemuxConn) registerPending(txID stunTxID, ch chan stunResponse) {
	d.pendingMu.Lock()
	d.pending[txID] = ch
	d.pendingMu.Unlock()
}

func (d *StunDemuxConn) unregisterPending(txID stunTxID) {
	d.pendingMu.Lock()
	delete(d.pending, txID)
	d.pendingMu.Unlock()
}

func (d *StunDemuxConn) wakeStandalonePump() {
	d.pumpWakeMu.Lock()
	if d.standaloneActive.Load() {
		_ = d.inner.SetReadDeadline(time.Now())
	}
	d.pumpWakeMu.Unlock()
}

// startStandalonePump pumps d.inner when no external QUIC reader owns ReadFrom (e.g. pulse doctor
// or pre-dial client NAT discovery). Any non-STUN packet is buffered for the future QUIC reader.
func (d *StunDemuxConn) startStandalonePump(ctx context.Context) func() {
	if d.externalReader.Load() {
		return func() {}
	}
	d.standalonePumpMu.Lock()
	if d.externalReader.Load() {
		d.standalonePumpMu.Unlock()
		return func() {}
	}

	pumpCtx, pumpCancel := context.WithCancel(ctx)
	d.pumpWakeMu.Lock()
	d.standaloneActive.Store(true)
	d.pumpWakeMu.Unlock()

	done := make(chan struct{})
	go func() {
		defer func() {
			d.pumpWakeMu.Lock()
			d.standaloneActive.Store(false)
			_ = d.inner.SetReadDeadline(time.Time{})
			d.pumpWakeMu.Unlock()
			d.standalonePumpMu.Unlock()
			close(done)
		}()

		buf := make([]byte, 2048)
		for {
			if pumpCtx.Err() != nil || d.externalReader.Load() {
				return
			}
			select {
			case <-d.closedCh:
				return
			default:
			}

			stepDeadline := time.Now().Add(25 * time.Millisecond)
			if dl, ok := pumpCtx.Deadline(); ok && dl.Before(stepDeadline) {
				stepDeadline = dl
			}
			_ = d.inner.SetReadDeadline(stepDeadline)

			n, addr, err := d.inner.ReadFrom(buf)
			if err != nil {
				var netErr net.Error
				if errors.As(err, &netErr) && netErr.Timeout() {
					continue
				}
				return
			}
			if isSTUNPacket(buf[:n]) {
				d.handleSTUNPacket(buf[:n], addr)
				continue
			}
			d.pushDeferred(buf[:n], addr)
		}
	}()

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			pumpCancel()
			d.wakeStandalonePump()
			<-done
		})
	}
}

func resolveUDPAddrContext(ctx context.Context, localAddr net.Addr, rawAddr string) (*net.UDPAddr, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(rawAddr))
	if err != nil {
		return nil, fmt.Errorf("stun: invalid address %q: %w", rawAddr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("stun: invalid port %q", portStr)
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return &net.UDPAddr{IP: ip4, Port: port}, nil
		}
		return &net.UDPAddr{IP: ip, Port: port}, nil
	}

	network := "ip4"
	if la, ok := localAddr.(*net.UDPAddr); ok && la != nil && la.IP != nil {
		if la.IP.To4() == nil && !la.IP.IsUnspecified() {
			network = "ip6"
		}
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, network, host)
	if (err != nil || len(ips) == 0) && network == "ip4" {
		ips, err = net.DefaultResolver.LookupIP(ctx, "ip", host)
	}
	if err != nil || len(ips) == 0 {
		if err == nil {
			err = errors.New("no IP addresses resolved")
		}
		return nil, fmt.Errorf("stun: resolve %q: %w", rawAddr, err)
	}
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			return &net.UDPAddr{IP: ip4, Port: port}, nil
		}
	}
	return &net.UDPAddr{IP: ips[0], Port: port}, nil
}

func (d *StunDemuxConn) probeServer(ctx context.Context, server string) STUNProbeResult {
	res := STUNProbeResult{Server: server}
	target, err := resolveUDPAddrContext(ctx, d.LocalAddr(), server)
	if err != nil {
		res.Err = err
		return res
	}

	replyCh := make(chan stunResponse, 2)
	tx1 := newSTUNTxID()
	d.registerPending(tx1, replyCh)
	defer d.unregisterPending(tx1)

	pkt1 := encodeSTUNBindingRequest(tx1)
	sent1 := time.Now()
	if _, err := d.WriteTo(pkt1[:], target); err != nil {
		res.Err = err
		return res
	}

	retryTimer := time.NewTimer(stunRetryAfter)
	defer retryTimer.Stop()

	var tx2 stunTxID
	var sent2 time.Time
	retried := false

	for {
		select {
		case rep := <-replyCh:
			if rep.err != nil {
				res.Err = rep.err
				return res
			}
			if rep.mappedAddr == nil || rep.mappedAddr.IP == nil || rep.mappedAddr.Port <= 0 {
				res.Err = errors.New("stun: response missing mapped address")
				return res
			}
			sentAt := sent1
			if retried && !sent2.IsZero() && rep.receivedAt.Sub(sent2) >= 0 && rep.receivedAt.Sub(sent1) > stunRetryAfter {
				sentAt = sent2
			}
			rtt := rep.receivedAt.Sub(sentAt)
			if rtt < 0 {
				rtt = 0
			}
			res.MappedAddr = net.JoinHostPort(rep.mappedAddr.IP.String(), strconv.Itoa(rep.mappedAddr.Port))
			res.RTTMs = math.Round(float64(rtt.Microseconds())/10.0) / 100.0
			return res

		case <-retryTimer.C:
			if !retried {
				retried = true
				tx2 = newSTUNTxID()
				d.registerPending(tx2, replyCh)
				defer d.unregisterPending(tx2)
				pkt2 := encodeSTUNBindingRequest(tx2)
				sent2 = time.Now()
				_, _ = d.WriteTo(pkt2[:], target)
			}

		case <-ctx.Done():
			res.Err = ctx.Err()
			return res

		case <-d.closedCh:
			res.Err = net.ErrClosed
			return res
		}
	}
}

func isOpenPublicMapping(mappedAddr string, localAddr net.Addr) bool {
	localUDP, ok := localAddr.(*net.UDPAddr)
	if !ok || localUDP == nil || localUDP.Port <= 0 {
		return false
	}
	host, portStr, err := net.SplitHostPort(mappedAddr)
	if err != nil {
		return false
	}
	mappedPort, err := strconv.Atoi(portStr)
	if err != nil || mappedPort != localUDP.Port {
		return false
	}
	mappedIP := net.ParseIP(strings.Trim(host, "[]"))
	if mappedIP == nil || mappedIP.IsLoopback() || mappedIP.IsPrivate() || mappedIP.IsLinkLocalUnicast() || mappedIP.IsUnspecified() {
		return false
	}
	ifaces, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range ifaces {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.Equal(mappedIP) {
			return true
		}
	}
	return false
}

// DiscoverNAT queries multiple STUN servers in parallel from the shared UDP socket and
// classifies the NAT mapping as open, endpoint-independent, symmetric, or local-only.
func (d *StunDemuxConn) DiscoverNAT(ctx context.Context, servers []string, timeout time.Duration) NATDiscoveryResult {
	if len(servers) == 0 {
		servers = DefaultSTUNServers
	}
	if timeout <= 0 {
		timeout = DefaultSTUNTimeout
	}
	if ctx == nil {
		ctx = context.Background()
	}

	discoverCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stopPump := d.startStandalonePump(discoverCtx)
	defer stopPump()

	results := make([]STUNProbeResult, len(servers))
	var wg sync.WaitGroup
	for i, srv := range servers {
		wg.Add(1)
		go func(idx int, serverAddr string) {
			defer wg.Done()
			results[idx] = d.probeServer(discoverCtx, serverAddr)
		}(i, srv)
	}
	wg.Wait()

	out := NATDiscoveryResult{
		NATType:       NATTypeLocalOnly,
		ServerResults: results,
		DiscoveredAt:  time.Now().UTC(),
	}

	var successes []STUNProbeResult
	bestRTT := math.MaxFloat64
	for _, r := range results {
		if r.Err == nil && r.MappedAddr != "" {
			successes = append(successes, r)
			if r.RTTMs < bestRTT {
				bestRTT = r.RTTMs
				out.PublicAddr = r.MappedAddr
				out.PrimaryServer = r.Server
				out.STUNRTTMs = r.RTTMs
			}
		}
	}

	if len(successes) == 0 {
		return out
	}

	if len(successes) >= 2 {
		first := successes[0].MappedAddr
		allSame := true
		for _, r := range successes[1:] {
			if r.MappedAddr != first {
				allSame = false
				break
			}
		}
		if !allSame {
			out.NATType = NATTypeSymmetric
			return out
		}
	}

	if isOpenPublicMapping(out.PublicAddr, d.LocalAddr()) {
		out.NATType = NATTypeOpen
		return out
	}
	out.NATType = NATTypeEndpointIndependent
	return out
}

// PunchPeer sends a burst of 5 lightweight STUN Binding probes spaced 20 ms apart from the
// shared QUIC UDP socket toward peerAddr to open server/client NAT pinholes for QUIC Initial packets.
func (d *StunDemuxConn) PunchPeer(ctx context.Context, peerAddr string) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target, err := resolveUDPAddrContext(ctx, d.LocalAddr(), peerAddr)
	if err != nil {
		return 0, err
	}
	if target.IP == nil || target.IP.IsUnspecified() || target.IP.IsMulticast() {
		return 0, fmt.Errorf("stun: disallowed peer punch IP %q", peerAddr)
	}

	sent := 0
	for i := range DefaultPunchProbeCount {
		select {
		case <-ctx.Done():
			return sent, ctx.Err()
		case <-d.closedCh:
			return sent, net.ErrClosed
		default:
		}

		req := encodeSTUNBindingRequest(newSTUNTxID())
		if _, err := d.WriteTo(req[:], target); err != nil {
			return sent, err
		}
		sent++
		d.punchProbesSent.Add(1)

		if i < DefaultPunchProbeCount-1 {
			timer := time.NewTimer(DefaultPunchProbeInterval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return sent, ctx.Err()
			case <-d.closedCh:
				timer.Stop()
				return sent, net.ErrClosed
			}
		}
	}
	return sent, nil
}

// RunKeepalive sends periodic STUN Binding probes every interval (default 20s) to keep the
// router's UDP NAT pinhole alive while the QUIC server runs, invoking onUpdate when a response arrives.
func (d *StunDemuxConn) RunKeepalive(
	ctx context.Context,
	serverAddr string,
	interval time.Duration,
	onUpdate func(mappedAddr string, rttMs float64),
) {
	if strings.TrimSpace(serverAddr) == "" {
		return
	}
	if interval <= 0 {
		interval = DefaultNATKeepaliveInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.closedCh:
			return
		case <-ticker.C:
			probeCtx, cancel := context.WithTimeout(ctx, DefaultSTUNTimeout)
			d.keepalivesSent.Add(1)
			res := d.probeServer(probeCtx, serverAddr)
			cancel()
			if res.Err == nil && res.MappedAddr != "" && onUpdate != nil {
				onUpdate(res.MappedAddr, res.RTTMs)
			}
		}
	}
}
