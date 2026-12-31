package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

// ---------------------------------------------------------------------------
// In-process virtual WAN router, Cone NAT, Symmetric NAT & RFC 5389 STUN server
// ---------------------------------------------------------------------------

type simTimeoutError struct{}

func (simTimeoutError) Error() string   { return "i/o timeout" }
func (simTimeoutError) Timeout() bool   { return true }
func (simTimeoutError) Temporary() bool { return true }

type simPacket struct {
	data []byte
	from *net.UDPAddr
}

type simWANEndpoint interface {
	DeliverFromWAN(src, dst *net.UDPAddr, payload []byte)
}

type simWANRouter struct {
	mu        sync.RWMutex
	endpoints map[string]simWANEndpoint // keyed by WAN IP string
}

func newSimWANRouter() *simWANRouter {
	return &simWANRouter{
		endpoints: make(map[string]simWANEndpoint),
	}
}

func (r *simWANRouter) Register(ip string, ep simWANEndpoint) {
	r.mu.Lock()
	r.endpoints[ip] = ep
	r.mu.Unlock()
}

func (r *simWANRouter) Route(src, dst *net.UDPAddr, payload []byte) {
	if dst == nil || dst.IP == nil {
		return
	}
	r.mu.RLock()
	ep := r.endpoints[dst.IP.String()]
	r.mu.RUnlock()
	if ep == nil {
		return
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	srcCopy := &net.UDPAddr{IP: append(net.IP(nil), src.IP...), Port: src.Port}
	dstCopy := &net.UDPAddr{IP: append(net.IP(nil), dst.IP...), Port: dst.Port}
	ep.DeliverFromWAN(srcCopy, dstCopy, cp)
}

// simSTUNServer is a real in-process RFC 5389 STUN server attached to simWANRouter.
type simSTUNServer struct {
	router         *simWANRouter
	addr           *net.UDPAddr
	requestsServed atomic.Uint64
}

func newSimSTUNServer(router *simWANRouter, ip string, port int) *simSTUNServer {
	s := &simSTUNServer{
		router: router,
		addr:   &net.UDPAddr{IP: net.ParseIP(ip).To4(), Port: port},
	}
	router.Register(s.addr.IP.String(), s)
	return s
}

func (s *simSTUNServer) AddrString() string {
	return net.JoinHostPort(s.addr.IP.String(), strconv.Itoa(s.addr.Port))
}

func (s *simSTUNServer) DeliverFromWAN(src, dst *net.UDPAddr, payload []byte) {
	if dst.Port != s.addr.Port {
		return
	}
	msgType, txID, _, err := parseSTUNMessage(payload)
	if err != nil || msgType != stunTypeBindingRequest {
		return
	}
	resp, err := encodeSTUNBindingResponse(txID, src)
	if err != nil {
		return
	}
	s.requestsServed.Add(1)
	s.router.Route(s.addr, src, resp)
}

// simNATConn implements net.PacketConn for a host sitting behind a simulated NAT router.
type simNATConn struct {
	localAddr *net.UDPAddr
	sendFn    func(dst *net.UDPAddr, payload []byte) error

	recvCh   chan simPacket
	closedCh chan struct{}
	closeOne sync.Once

	dlMu     sync.Mutex
	readDL   time.Time
	dlNotify chan struct{}
}

func newSimNATConn(localAddr *net.UDPAddr, sendFn func(dst *net.UDPAddr, payload []byte) error) *simNATConn {
	return &simNATConn{
		localAddr: &net.UDPAddr{IP: append(net.IP(nil), localAddr.IP...), Port: localAddr.Port},
		sendFn:    sendFn,
		recvCh:    make(chan simPacket, 1024),
		closedCh:  make(chan struct{}),
		dlNotify:  make(chan struct{}),
	}
}

func (c *simNATConn) enqueue(from *net.UDPAddr, payload []byte) {
	select {
	case <-c.closedCh:
		return
	default:
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	select {
	case c.recvCh <- simPacket{data: cp, from: from}:
	default:
	}
}

func (c *simNATConn) SetReadBuffer(_ int) error  { return nil }
func (c *simNATConn) SetWriteBuffer(_ int) error { return nil }

func (c *simNATConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		c.dlMu.Lock()
		dl := c.readDL
		notify := c.dlNotify
		c.dlMu.Unlock()

		// Fast path: check closed or already queued packet before touching timers.
		select {
		case <-c.closedCh:
			return 0, nil, net.ErrClosed
		default:
		}
		if !dl.IsZero() && !time.Now().Before(dl) {
			return 0, nil, simTimeoutError{}
		}
		select {
		case pkt := <-c.recvCh:
			n := copy(b, pkt.data)
			return n, pkt.from, nil
		default:
		}

		var timer *time.Timer
		var timerC <-chan time.Time
		if !dl.IsZero() {
			wait := time.Until(dl)
			if wait <= 0 {
				return 0, nil, simTimeoutError{}
			}
			timer = time.NewTimer(wait)
			timerC = timer.C
		}

		select {
		case <-c.closedCh:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case pkt := <-c.recvCh:
			if timer != nil {
				timer.Stop()
			}
			n := copy(b, pkt.data)
			return n, pkt.from, nil
		case <-timerC:
			return 0, nil, simTimeoutError{}
		case <-notify:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *simNATConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closedCh:
		return 0, net.ErrClosed
	default:
	}
	udpDst, ok := addr.(*net.UDPAddr)
	if !ok || udpDst == nil {
		return 0, fmt.Errorf("sim-nat: unsupported addr type %T", addr)
	}
	if err := c.sendFn(udpDst, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (c *simNATConn) Close() error {
	c.closeOne.Do(func() {
		close(c.closedCh)
	})
	return nil
}

func (c *simNATConn) LocalAddr() net.Addr {
	return c.localAddr
}

func (c *simNATConn) SetDeadline(t time.Time) error {
	return c.SetReadDeadline(t)
}

func (c *simNATConn) SetReadDeadline(t time.Time) error {
	c.dlMu.Lock()
	c.readDL = t
	close(c.dlNotify)
	c.dlNotify = make(chan struct{})
	c.dlMu.Unlock()
	return nil
}

func (c *simNATConn) SetWriteDeadline(_ time.Time) error {
	return nil
}

type simPinholeKey struct {
	pubPort int
	peer    string
}

// SimConeNAT simulates an RFC 4787 Endpoint-Independent Mapping + Address/Port-Restricted
// Filtering NAT router: every LAN socket maps to one stable external ip:port, and unsolicited
// inbound packets are strictly DROPPED until an outbound packet punches a pinhole for that peer.
type SimConeNAT struct {
	router   *simWANRouter
	publicIP net.IP

	mu         sync.Mutex
	nextPort   int
	lanToPub   map[string]int
	pubToConn  map[int]*simNATConn
	pinholes   map[simPinholeKey]struct{}
	lanConns   map[string]*simNATConn

	droppedInbound   atomic.Uint64
	forwardedInbound atomic.Uint64
	outboundPackets  atomic.Uint64
}

func NewSimConeNAT(router *simWANRouter, publicIP string, basePort int) *SimConeNAT {
	ip := net.ParseIP(publicIP).To4()
	n := &SimConeNAT{
		router:    router,
		publicIP:  ip,
		nextPort:  basePort,
		lanToPub:  make(map[string]int),
		pubToConn: make(map[int]*simNATConn),
		pinholes:  make(map[simPinholeKey]struct{}),
		lanConns:  make(map[string]*simNATConn),
	}
	router.Register(ip.String(), n)
	return n
}

func (n *SimConeNAT) ListenLAN(lanIP string, lanPort int) *simNATConn {
	lanAddr := &net.UDPAddr{IP: net.ParseIP(lanIP).To4(), Port: lanPort}
	lanKey := lanAddr.String()

	var conn *simNATConn
	conn = newSimNATConn(lanAddr, func(dst *net.UDPAddr, payload []byte) error {
		n.mu.Lock()
		pubPort, ok := n.lanToPub[lanKey]
		if !ok {
			pubPort = n.nextPort
			n.nextPort++
			n.lanToPub[lanKey] = pubPort
			n.pubToConn[pubPort] = conn
		}
		// Record outbound pinhole allowing return traffic from this exact remote ip:port.
		n.pinholes[simPinholeKey{pubPort: pubPort, peer: dst.String()}] = struct{}{}
		n.mu.Unlock()

		n.outboundPackets.Add(1)
		pubSrc := &net.UDPAddr{IP: append(net.IP(nil), n.publicIP...), Port: pubPort}
		n.router.Route(pubSrc, dst, payload)
		return nil
	})

	n.mu.Lock()
	n.lanConns[lanKey] = conn
	n.mu.Unlock()
	return conn
}

func (n *SimConeNAT) DeliverFromWAN(src, dst *net.UDPAddr, payload []byte) {
	n.mu.Lock()
	conn := n.pubToConn[dst.Port]
	_, allowed := n.pinholes[simPinholeKey{pubPort: dst.Port, peer: src.String()}]
	n.mu.Unlock()

	if conn == nil || !allowed {
		n.droppedInbound.Add(1)
		return
	}
	n.forwardedInbound.Add(1)
	conn.enqueue(src, payload)
}

func (n *SimConeNAT) DroppedInbound() uint64   { return n.droppedInbound.Load() }
func (n *SimConeNAT) ForwardedInbound() uint64 { return n.forwardedInbound.Load() }

// SimSymmetricNAT simulates an RFC 4787 Endpoint-Dependent Mapping NAT router: each unique
// destination (remote ip:port) receives a brand-new external port, defeating naive hole-punching.
type SimSymmetricNAT struct {
	router   *simWANRouter
	publicIP net.IP

	mu         sync.Mutex
	nextPort   int
	flowToPub  map[string]int
	pubToFlow  map[int]struct {
		conn *simNATConn
		peer string
	}

	droppedInbound   atomic.Uint64
	forwardedInbound atomic.Uint64
}

func NewSimSymmetricNAT(router *simWANRouter, publicIP string, basePort int) *SimSymmetricNAT {
	ip := net.ParseIP(publicIP).To4()
	n := &SimSymmetricNAT{
		router:    router,
		publicIP:  ip,
		nextPort:  basePort,
		flowToPub: make(map[string]int),
		pubToFlow: make(map[int]struct {
			conn *simNATConn
			peer string
		}),
	}
	router.Register(ip.String(), n)
	return n
}

func (n *SimSymmetricNAT) ListenLAN(lanIP string, lanPort int) *simNATConn {
	lanAddr := &net.UDPAddr{IP: net.ParseIP(lanIP).To4(), Port: lanPort}
	lanKey := lanAddr.String()

	var conn *simNATConn
	conn = newSimNATConn(lanAddr, func(dst *net.UDPAddr, payload []byte) error {
		dstKey := dst.String()
		flowKey := lanKey + "->" + dstKey

		n.mu.Lock()
		pubPort, ok := n.flowToPub[flowKey]
		if !ok {
			pubPort = n.nextPort
			n.nextPort++
			n.flowToPub[flowKey] = pubPort
			n.pubToFlow[pubPort] = struct {
				conn *simNATConn
				peer string
			}{conn: conn, peer: dstKey}
		}
		n.mu.Unlock()

		pubSrc := &net.UDPAddr{IP: append(net.IP(nil), n.publicIP...), Port: pubPort}
		n.router.Route(pubSrc, dst, payload)
		return nil
	})
	return conn
}

func (n *SimSymmetricNAT) DeliverFromWAN(src, dst *net.UDPAddr, payload []byte) {
	n.mu.Lock()
	entry, ok := n.pubToFlow[dst.Port]
	n.mu.Unlock()
	if !ok || entry.conn == nil || entry.peer != src.String() {
		n.droppedInbound.Add(1)
		return
	}
	n.forwardedInbound.Add(1)
	entry.conn.enqueue(src, payload)
}

func dialWTThroughTransport(
	ctx context.Context,
	qTransport *quic.Transport,
	wtURL string,
	expectedHashB64 string,
) (*webtransport.Dialer, *http.Response, *webtransport.Session, error) {
	expectedHash, err := base64.StdEncoding.DecodeString(expectedHashB64)
	if err != nil || len(expectedHash) != 32 {
		return nil, nil, nil, fmt.Errorf("invalid expectedHashB64: %v", err)
	}
	d := &webtransport.Dialer{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true,
			NextProtos:         []string{http3.NextProtoH3},
			MinVersion:         tls.VersionTLS13,
			VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				if len(rawCerts) == 0 {
					return errors.New("no peer certificate")
				}
				sum := sha256.Sum256(rawCerts[0])
				if !bytes.Equal(sum[:], expectedHash) {
					return errors.New("serverCertificateHashes SHA-256 mismatch")
				}
				return nil
			},
		},
		QUICConfig: &quic.Config{
			EnableDatagrams:                  true,
			EnableStreamResetPartialDelivery: true,
			HandshakeIdleTimeout:             2 * time.Second,
		},
		DialAddr: func(dCtx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
			udpAddr, rErr := net.ResolveUDPAddr("udp", addr)
			if rErr != nil {
				return nil, rErr
			}
			return qTransport.DialEarly(dCtx, udpAddr, tlsCfg, cfg)
		},
	}
	rsp, sess, err := d.Dial(ctx, wtURL, nil)
	return d, rsp, sess, err
}

// ---------------------------------------------------------------------------
// Unit Test: RFC 5389 IPv4/IPv6 codec + zero-allocation QUIC demux fast path
// ---------------------------------------------------------------------------

type fakePacketConn struct {
	local *net.UDPAddr
	pkt   []byte
	from  *net.UDPAddr
}

func (f *fakePacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n := copy(b, f.pkt)
	return n, f.from, nil
}
func (f *fakePacketConn) WriteTo(b []byte, _ net.Addr) (int, error) { return len(b), nil }
func (f *fakePacketConn) Close() error                              { return nil }
func (f *fakePacketConn) LocalAddr() net.Addr                       { return f.local }
func (f *fakePacketConn) SetDeadline(time.Time) error               { return nil }
func (f *fakePacketConn) SetReadDeadline(time.Time) error           { return nil }
func (f *fakePacketConn) SetWriteDeadline(time.Time) error          { return nil }

func TestSTUN_RFC5389CodecAndZeroAllocDemux(t *testing.T) {
	tx := newSTUNTxID()
	req := encodeSTUNBindingRequest(tx)
	if !isSTUNPacket(req[:]) {
		t.Fatal("Binding Request failed isSTUNPacket check")
	}
	msgType, parsedTx, mapped, err := parseSTUNMessage(req[:])
	if err != nil || msgType != stunTypeBindingRequest || parsedTx != tx || mapped != nil {
		t.Fatalf("parse Binding Request = (%x, %x, %v, %v)", msgType, parsedTx, mapped, err)
	}

	// IPv4 XOR-MAPPED-ADDRESS round-trip.
	v4Addr := &net.UDPAddr{IP: net.ParseIP("198.51.100.42").To4(), Port: 54321}
	v4Resp, err := encodeSTUNBindingResponse(tx, v4Addr)
	if err != nil {
		t.Fatalf("encode IPv4 XOR response: %v", err)
	}
	mt, rxTx, rxAddr, err := parseSTUNMessage(v4Resp)
	if err != nil || mt != stunTypeBindingSuccessResp || rxTx != tx || rxAddr.String() != v4Addr.String() {
		t.Fatalf("IPv4 XOR parse mismatch: mt=%x addr=%v want=%v err=%v", mt, rxAddr, v4Addr, err)
	}

	// IPv6 XOR-MAPPED-ADDRESS round-trip.
	v6Addr := &net.UDPAddr{IP: net.ParseIP("2001:db8:85a3::8a2e:370:7334"), Port: 61234}
	v6Resp, err := encodeSTUNBindingResponse(tx, v6Addr)
	if err != nil {
		t.Fatalf("encode IPv6 XOR response: %v", err)
	}
	mt6, rxTx6, rxAddr6, err := parseSTUNMessage(v6Resp)
	if err != nil || mt6 != stunTypeBindingSuccessResp || rxTx6 != tx || !rxAddr6.IP.Equal(v6Addr.IP) || rxAddr6.Port != v6Addr.Port {
		t.Fatalf("IPv6 XOR parse mismatch: mt=%x addr=%v want=%v err=%v", mt6, rxAddr6, v6Addr, err)
	}

	// Legacy MAPPED-ADDRESS fallback (IPv4 + IPv6).
	m4Resp, err := encodeSTUNBindingResponseMapped(tx, v4Addr)
	if err != nil {
		t.Fatalf("encode IPv4 MAPPED response: %v", err)
	}
	if _, _, got, err := parseSTUNMessage(m4Resp); err != nil || got.String() != v4Addr.String() {
		t.Fatalf("IPv4 MAPPED parse mismatch: got=%v want=%v err=%v", got, v4Addr, err)
	}
	m6Resp, err := encodeSTUNBindingResponseMapped(tx, v6Addr)
	if err != nil {
		t.Fatalf("encode IPv6 MAPPED response: %v", err)
	}
	if _, _, got, err := parseSTUNMessage(m6Resp); err != nil || !got.IP.Equal(v6Addr.IP) || got.Port != v6Addr.Port {
		t.Fatalf("IPv6 MAPPED parse mismatch: got=%v want=%v err=%v", got, v6Addr, err)
	}

	// RFC 7983 demux rule: short packets, wrong cookie, DTLS (20..63), QUIC Long (0xC0..0xFF),
	// and QUIC Short (0x40..0x7F) MUST NOT match STUN, and StunDemuxConn.ReadFrom MUST incur
	// 0 heap allocations on the QUIC hot path!
	if isSTUNPacket(req[:19]) {
		t.Fatal("truncated 19-byte packet falsely classified as STUN")
	}
	badCookie := req
	badCookie[4] ^= 0xFF
	if isSTUNPacket(badCookie[:]) {
		t.Fatal("wrong magic cookie falsely classified as STUN")
	}
	dtlsPkt := make([]byte, 64)
	dtlsPkt[0] = 22 // DTLS handshake byte range [20..63] without magic cookie
	if isSTUNPacket(dtlsPkt) {
		t.Fatal("DTLS packet falsely classified as STUN")
	}
	quicLong := make([]byte, 1200)
	quicLong[0] = 0xC3 // QUIC Initial Long Header (bits 7..6 == 11)
	if isSTUNPacket(quicLong) {
		t.Fatal("QUIC Long Header falsely classified as STUN")
	}
	quicShort := make([]byte, 1200)
	quicShort[0] = 0x43 // QUIC 1-RTT Short Header (bit 6 == 1)
	if isSTUNPacket(quicShort) {
		t.Fatal("QUIC Short Header falsely classified as STUN")
	}

	fake := &fakePacketConn{
		local: &net.UDPAddr{IP: net.ParseIP("10.0.0.2"), Port: 18775},
		pkt:   quicShort,
		from:  &net.UDPAddr{IP: net.ParseIP("203.0.113.9"), Port: 44321},
	}
	demux := NewStunDemuxConn(fake)
	demux.MarkManagedByQUIC()
	readBuf := make([]byte, 1500)
	// Warm once then prove 0 allocs/op on QUIC passthrough!
	if n, _, err := demux.ReadFrom(readBuf); err != nil || n != len(quicShort) {
		t.Fatalf("warmup ReadFrom = (%d, %v)", n, err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		n, _, err := demux.ReadFrom(readBuf)
		if err != nil || n != len(quicShort) {
			t.Fatalf("ReadFrom failed: n=%d err=%v", n, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("QUIC hot-path ReadFrom allocated %.2f allocs/op, want 0", allocs)
	}
}

// ---------------------------------------------------------------------------
// Test 1: Unsolicited QUIC Initial across Dual Cone NATs is DROPPED
// ---------------------------------------------------------------------------

func TestDualNAT_UnsolicitedQUICInitialDropped(t *testing.T) {
	router := newSimWANRouter()
	stun1 := newSimSTUNServer(router, "192.0.2.1", 3478)
	stun2 := newSimSTUNServer(router, "192.0.2.2", 19302)
	stunServers := []string{stun1.AddrString(), stun2.AddrString()}

	natA := NewSimConeNAT(router, "198.51.100.10", 40000)
	natB := NewSimConeNAT(router, "203.0.113.20", 50000)

	serverRawConn := natA.ListenLAN("10.1.0.2", 18775)
	clientRawConn := natB.ListenLAN("10.2.0.2", 52000)

	host := newMockV8Host()
	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:  "10.1.0.2:18775",
		PacketConn:  serverRawConn,
		STUNServers: stunServers,
		Host:        host,
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srvNAT := srv.WaitNATDiscovery(ctx)
	if srvNAT.NATType != NATTypeEndpointIndependent || srvNAT.PublicAddr == "" {
		t.Fatalf("server NAT discovery = %+v, want endpoint-independent with publicAddr", srvNAT)
	}

	clientDemux := NewStunDemuxConn(clientRawConn)
	defer func() { _ = clientDemux.Close() }()
	cliNAT := clientDemux.DiscoverNAT(ctx, stunServers, DefaultSTUNTimeout)
	if cliNAT.NATType != NATTypeEndpointIndependent || cliNAT.PublicAddr == "" {
		t.Fatalf("client NAT discovery = %+v, want endpoint-independent with publicAddr", cliNAT)
	}

	// Attempt unsolicited QUIC/WebTransport dial from Client behind NAT-B to Server behind NAT-A
	// WITHOUT punching NAT-A first -> NAT-A MUST drop every incoming QUIC Initial!
	qTransport := &quic.Transport{Conn: clientDemux}
	defer func() { _ = qTransport.Close() }()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 450*time.Millisecond)
	defer dialCancel()
	wtURL := "https://" + srvNAT.PublicAddr + "/wt"
	dialer, _, sess, dialErr := dialWTThroughTransport(dialCtx, qTransport, wtURL, srv.CertHashSHA256Base64())
	if dialer != nil {
		defer dialer.Close()
	}
	if dialErr == nil {
		_ = sess.CloseWithError(0, "unexpected success")
		t.Fatalf("unsolicited QUIC Initial unexpectedly succeeded through unpunched NAT-A!")
	}
	if dropped := natA.DroppedInbound(); dropped == 0 {
		t.Fatalf("expected SimConeNAT A to drop unsolicited QUIC Initial packets, got dropped=%d", dropped)
	}
	if srv.SessionCount() != 0 {
		t.Fatalf("expected 0 server sessions after dropped unsolicited dial, got %d", srv.SessionCount())
	}
	t.Logf("Test 1 PASS: unsolicited QUIC Initial blocked by NAT-A (dropped=%d packets, err=%v)", natA.DroppedInbound(), dialErr)
}

// ---------------------------------------------------------------------------
// Test 2: Simultaneous Hole-Punch + Live QUIC HTTP/3 + 30 Real 0x06+0x53 FEC Frames
// ---------------------------------------------------------------------------

func TestDualNAT_HolePunchLiveQUIC30CauchyFECFrames(t *testing.T) {
	router := newSimWANRouter()
	stun1 := newSimSTUNServer(router, "192.0.2.1", 3478)
	stun2 := newSimSTUNServer(router, "192.0.2.2", 19302)
	stunServers := []string{stun1.AddrString(), stun2.AddrString()}

	natA := NewSimConeNAT(router, "198.51.100.10", 41000)
	natB := NewSimConeNAT(router, "203.0.113.20", 51000)

	serverRawConn := natA.ListenLAN("10.1.0.2", 18775)
	clientRawConn := natB.ListenLAN("10.2.0.2", 52100)

	secret := "punch-proof-secret-token-0123456"
	auth := NewTokenAuth(secret)
	host := newMockV8Host()

	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:           "10.1.0.2:18775",
		PacketConn:           serverRawConn,
		STUNServers:          stunServers,
		NATKeepaliveInterval: 40 * time.Millisecond,
		Auth:                 auth,
		Host:                 host,
		AdaptiveFEC:          BoolPtr(true),
		InitialLossRate:      0.10,
		PacerConfig: PacerConfig{
			FPS:          60,
			TargetSpread: 1 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	// 1. Verify Server NAT discovery + /wt-info metadata advertisement.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srvNAT := srv.WaitNATDiscovery(ctx)
	if srvNAT.NATType != NATTypeEndpointIndependent {
		t.Fatalf("server NATType = %q, want %q", srvNAT.NATType, NATTypeEndpointIndependent)
	}
	if srvNAT.PublicAddr != "198.51.100.10:41000" {
		t.Fatalf("server PublicAddr = %q, want 198.51.100.10:41000", srvNAT.PublicAddr)
	}

	infoRec := httptest.NewRecorder()
	infoReq := httptest.NewRequest(http.MethodGet, "http://198.51.100.10:18774/wt-info", nil)
	infoReq.Host = "198.51.100.10:18774"
	srv.HandleCertHash(infoRec, infoReq)
	var wtInfo WebTransportCertHashResponse
	if err := json.Unmarshal(infoRec.Body.Bytes(), &wtInfo); err != nil {
		t.Fatalf("unmarshal /wt-info: %v", err)
	}
	if wtInfo.PublicAddr != srvNAT.PublicAddr || wtInfo.NATType != NATTypeEndpointIndependent || wtInfo.PunchEndpoint != "/wt-punch" {
		t.Fatalf("unexpected /wt-info NAT fields: %+v", wtInfo)
	}

	// 2. Verify Client NAT discovery behind SimConeNAT B.
	clientDemux := NewStunDemuxConn(clientRawConn)
	defer func() { _ = clientDemux.Close() }()
	cliNAT := clientDemux.DiscoverNAT(ctx, stunServers, DefaultSTUNTimeout)
	if cliNAT.NATType != NATTypeEndpointIndependent || cliNAT.PublicAddr != "203.0.113.20:51000" {
		t.Fatalf("client NAT discovery = %+v, want endpoint-independent @ 203.0.113.20:51000", cliNAT)
	}

	// 3. Verify POST /wt-punch auth & input validation, then execute SIMULTANEOUS hole-punch!
	unauthRec := httptest.NewRecorder()
	unauthReq := httptest.NewRequest(http.MethodPost, "http://198.51.100.10:18774/wt-punch", strings.NewReader(`{"addr":"203.0.113.20:51000"}`))
	srv.HandlePunch(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth POST /wt-punch = %d, want 401", unauthRec.Code)
	}
	optRec := httptest.NewRecorder()
	srv.HandlePunch(optRec, httptest.NewRequest(http.MethodOptions, "http://198.51.100.10:18774/wt-punch", nil))
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS /wt-punch = %d, want 204", optRec.Code)
	}
	getRec := httptest.NewRecorder()
	getReq := httptest.NewRequest(http.MethodGet, "http://198.51.100.10:18774/wt-punch", nil)
	getReq.Header.Set("Authorization", "Bearer "+secret)
	srv.HandlePunch(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /wt-punch = %d, want 405", getRec.Code)
	}
	badRec := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodPost, "http://198.51.100.10:18774/wt-punch", strings.NewReader(`{"addr":"0.0.0.0:1234"}`))
	badReq.Header.Set("Authorization", "Bearer "+secret)
	srv.HandlePunch(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /wt-punch(0.0.0.0) = %d, want 400", badRec.Code)
	}

	var punchWG sync.WaitGroup
	var serverPunchResp WebTransportPunchResponse
	var serverPunchCode int
	var clientProbes int
	var clientPunchErr error

	punchWG.Add(2)
	go func() {
		defer punchWG.Done()
		pRec := httptest.NewRecorder()
		pReq := httptest.NewRequest(http.MethodPost, "http://198.51.100.10:18774/wt-punch", strings.NewReader(fmt.Sprintf(`{"addr":%q}`, cliNAT.PublicAddr)))
		pReq.Header.Set("Authorization", "Bearer "+secret)
		srv.HandlePunch(pRec, pReq)
		serverPunchCode = pRec.Code
		_ = json.Unmarshal(pRec.Body.Bytes(), &serverPunchResp)
	}()
	go func() {
		defer punchWG.Done()
		clientProbes, clientPunchErr = clientDemux.PunchPeer(ctx, srvNAT.PublicAddr)
	}()
	punchWG.Wait()

	if serverPunchCode != http.StatusOK || !serverPunchResp.OK || serverPunchResp.ProbesSent != DefaultPunchProbeCount {
		t.Fatalf("server POST /wt-punch failed: code=%d resp=%+v", serverPunchCode, serverPunchResp)
	}
	if clientPunchErr != nil || clientProbes != DefaultPunchProbeCount {
		t.Fatalf("client PunchPeer failed: probes=%d err=%v", clientProbes, clientPunchErr)
	}

	// 4. Establish a REAL quic-go / webtransport-go HTTP/3 session THROUGH BOTH SIMULATED CONE NATs!
	qTransport := &quic.Transport{Conn: clientDemux}
	defer func() { _ = qTransport.Close() }()

	wtURL := auth.AppendTokenQuery("https://" + srvNAT.PublicAddr + "/wt")
	dialer, rsp, clientSess, err := dialWTThroughTransport(ctx, qTransport, wtURL, wtInfo.Hash)
	if err != nil {
		t.Fatalf("WebTransport Dial through punched dual Cone NATs failed: %v", err)
	}
	defer dialer.Close()
	if rsp.StatusCode != http.StatusOK {
		t.Fatalf("WebTransport HTTP/3 CONNECT status = %d, want 200", rsp.StatusCode)
	}

	ctrlStream, err := clientSess.AcceptStream(ctx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "accept failed")
		t.Fatalf("AcceptStream(control) failed: %v", err)
	}
	defer func() {
		_ = ctrlStream.Close()
		_ = clientSess.CloseWithError(0, "done")
		deadline := time.Now().Add(2 * time.Second)
		for srv.SessionCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ctrlReader := bufio.NewReader(ctrlStream)
	helloLine, err := ctrlReader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read hello over dual-NAT QUIC: %v", err)
	}
	var hello WebTransportV8HelloMessage
	if err := json.Unmarshal(bytes.TrimSpace(helloLine), &hello); err != nil || hello.Transport != "webtransport-h3-quic" {
		t.Fatalf("unexpected hello over dual-NAT QUIC: %q err=%v", string(helloLine), err)
	}

	// Verify control-stream peer reflex punch (`{"t":"punch","addr":...}`) returns punch_ack too.
	if _, err := ctrlStream.Write([]byte(fmt.Sprintf(`{"t":"punch","addr":%q}`+"\n", cliNAT.PublicAddr))); err != nil {
		t.Fatalf("write control-stream punch: %v", err)
	}
	punchAckLine, err := ctrlReader.ReadBytes('\n')
	if err != nil || !bytes.Contains(punchAckLine, []byte(`"t":"punch_ack"`)) || !bytes.Contains(punchAckLine, []byte(`"ok":true`)) {
		t.Fatalf("unexpected control-stream punch_ack: %q err=%v", string(punchAckLine), err)
	}

	// 5. Stream 30 REAL 0x06 H.264 4:4:4 frames encoded as 0x53 Cauchy FEC QUIC datagrams
	//    end-to-end through BOTH SimConeNAT A and SimConeNAT B with ZERO TURN relay!
	const totalFrames = 30
	rng := rand.New(rand.NewSource(20261227))
	reasm := NewStripeReassembler()
	totalDatagrams := 0
	totalWireBytes := 0

	for i := range totalFrames {
		fid := uint32(i + 1)
		isKey := i == 0 || i == 15
		bodyLen := 7_500 + (i%5)*1_200
		if isKey {
			bodyLen = 22_000
		}
		rawFrame := makeRandomV8WireFrame(rng, 1, fid, isKey, bodyLen)
		srv.BroadcastFrame(rawFrame, 1, isKey)

		frameCtx, frameCancel := context.WithTimeout(ctx, 2*time.Second)
		var recovered []byte
		for recovered == nil {
			dgram, rErr := clientSess.ReceiveDatagram(frameCtx)
			if rErr != nil {
				frameCancel()
				t.Fatalf("ReceiveDatagram frame %d/%d failed: %v", fid, totalFrames, rErr)
			}
			if len(dgram) > UDPFECMaxPacketBytes {
				frameCancel()
				t.Fatalf("datagram len %d exceeds MTU cap %d", len(dgram), UDPFECMaxPacketBytes)
			}
			hdr, _, dErr := DecodeStripeHeader(dgram)
			if dErr != nil {
				frameCancel()
				t.Fatalf("DecodeStripeHeader frame %d: %v", fid, dErr)
			}
			if hdr.Magic != StripeMagic || (hdr.Flags&StripeFlagUDPFEC) == 0 {
				frameCancel()
				t.Fatalf("expected 0x53 Cauchy FEC datagram, got magic=0x%02x flags=0x%02x", hdr.Magic, hdr.Flags)
			}
			totalDatagrams++
			totalWireBytes += len(dgram)

			out, outHdr, done, iErr := reasm.Ingest(dgram)
			if iErr != nil {
				frameCancel()
				t.Fatalf("reasm.Ingest frame %d: %v", fid, iErr)
			}
			if done && outHdr.FrameID == fid {
				recovered = out
			}
		}
		frameCancel()

		if !bytes.Equal(recovered, rawFrame) {
			t.Fatalf("frame %d/%d bit-exact mismatch across dual Cone NATs (got %d B, want %d B)", fid, totalFrames, len(recovered), len(rawFrame))
		}
		decHdr, _, err := DecodeV8Header(recovered)
		if err != nil || decHdr.Magic != WireMagicV8 || decHdr.FrameID != fid {
			t.Fatalf("frame %d invalid 0x06 wire header: %+v err=%v", fid, decHdr, err)
		}
	}

	// Verify both NATs genuinely forwarded traffic AND periodic NAT pinhole keepalive fired.
	if natA.ForwardedInbound() == 0 || natB.ForwardedInbound() == 0 {
		t.Fatalf("expected traffic forwarded through both NATs: natA=%d natB=%d", natA.ForwardedInbound(), natB.ForwardedInbound())
	}
	stStats := srv.STUNConn().Stats()
	if stStats.STUNResponsesMatched < 2 || stStats.PunchProbesSent < DefaultPunchProbeCount || stStats.KeepalivesSent < 1 {
		t.Fatalf("unexpected STUN demux telemetry: %+v", stStats)
	}

	t.Logf("Test 2 PASS: Direct Dual-NAT HTTP/3 WebTransport QUIC (ZERO TURN) streamed %d/30 bit-exact 0x06+0x53 Cauchy FEC frames (%d datagrams, %d B) | server=%s (%s) <-> client=%s (%s) | natA_fwd=%d natB_fwd=%d | stun_stats=%+v",
		totalFrames, totalDatagrams, totalWireBytes,
		srvNAT.PublicAddr, srvNAT.NATType, cliNAT.PublicAddr, cliNAT.NATType,
		natA.ForwardedInbound(), natB.ForwardedInbound(), stStats)
}

// ---------------------------------------------------------------------------
// Test 3: SimSymmetricNAT accurately classified as "symmetric"
// ---------------------------------------------------------------------------

func TestSimSymmetricNAT_ClassifiedAsSymmetric(t *testing.T) {
	router := newSimWANRouter()
	stun1 := newSimSTUNServer(router, "192.0.2.1", 3478)
	stun2 := newSimSTUNServer(router, "192.0.2.2", 19302)
	stunServers := []string{stun1.AddrString(), stun2.AddrString()}

	symNAT := NewSimSymmetricNAT(router, "198.51.100.99", 45000)
	rawConn := symNAT.ListenLAN("10.3.0.2", 18775)

	// 1. Direct StunDemuxConn classification.
	demux := NewStunDemuxConn(rawConn)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	res := demux.DiscoverNAT(ctx, stunServers, DefaultSTUNTimeout)
	if res.NATType != NATTypeSymmetric {
		t.Fatalf("SimSymmetricNAT classified as %q, want %q (results=%+v)", res.NATType, NATTypeSymmetric, res.ServerResults)
	}
	if len(res.ServerResults) != 2 || res.ServerResults[0].Err != nil || res.ServerResults[1].Err != nil {
		t.Fatalf("expected 2 clean STUN replies through SimSymmetricNAT, got %+v", res.ServerResults)
	}
	if res.ServerResults[0].MappedAddr == res.ServerResults[1].MappedAddr {
		t.Fatalf("expected distinct external ports from SimSymmetricNAT, both returned %q", res.ServerResults[0].MappedAddr)
	}
	_ = demux.Close()

	// 2. Also verify WebTransportV8Server advertises natType="symmetric" in /wt-info!
	srvConn := symNAT.ListenLAN("10.3.0.3", 18775)
	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:  "10.3.0.3:18775",
		PacketConn:  srvConn,
		STUNServers: stunServers,
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer func() { _ = srv.Close() }()

	srvNAT := srv.WaitNATDiscovery(ctx)
	if srvNAT.NATType != NATTypeSymmetric {
		t.Fatalf("server NATType behind SimSymmetricNAT = %q, want symmetric", srvNAT.NATType)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://198.51.100.99:18774/wt-info", nil)
	srv.HandleCertHash(rec, req)
	var info WebTransportCertHashResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("unmarshal /wt-info: %v", err)
	}
	if info.NATType != NATTypeSymmetric || info.PublicAddr == "" {
		t.Fatalf("/wt-info behind SimSymmetricNAT = %+v, want natType=symmetric", info)
	}
	t.Logf("Test 3 PASS: SimSymmetricNAT accurately classified as %q (stun1=%s, stun2=%s)",
		res.NATType, res.ServerResults[0].MappedAddr, res.ServerResults[1].MappedAddr)
}

// ---------------------------------------------------------------------------
// Test 4: Optional Live STUN Smoke Probe (Cloudflare + Google, skips if offline)
// ---------------------------------------------------------------------------

func TestLiveSTUN_CloudflareAndGoogleSmokeProbe(t *testing.T) {
	if envBoolOr("PULSE_DISABLE_STUN", false) {
		t.Skip("PULSE_DISABLE_STUN=1 set")
	}

	udpAddr, err := net.ResolveUDPAddr("udp4", "0.0.0.0:0")
	if err != nil {
		t.Skipf("udp4 resolve unavailable: %v", err)
	}
	conn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		t.Skipf("udp4 bind unavailable: %v", err)
	}
	demux := NewStunDemuxConn(conn)
	defer func() { _ = demux.Close() }()

	res := demux.DiscoverNAT(context.Background(), DefaultSTUNServers, 1500*time.Millisecond)
	if res.NATType == NATTypeLocalOnly || res.PublicAddr == "" {
		t.Skipf("offline or UDP STUN blocked on this network: results=%+v", res.ServerResults)
	}

	host, portStr, err := net.SplitHostPort(res.PublicAddr)
	if err != nil || net.ParseIP(host) == nil {
		t.Fatalf("invalid live discovered publicAddr %q: %v", res.PublicAddr, err)
	}
	if port, err := strconv.Atoi(portStr); err != nil || port <= 0 || port > 65535 {
		t.Fatalf("invalid live discovered port %q", portStr)
	}
	t.Logf("Test 4 PASS (live STUN): publicAddr=%s natType=%s stunRttMs=%.2fms servers=%+v",
		res.PublicAddr, res.NATType, res.STUNRTTMs, res.ServerResults)
}

// ---------------------------------------------------------------------------
// Doctor STUN / NAT Traversal check test
// ---------------------------------------------------------------------------

func TestDoctor_STUNNATCheck(t *testing.T) {
	t.Setenv("PULSE_DISABLE_STUN", "1")
	disabledCheck := checkSTUNNAT(WebTransportDefaultListenAddr)
	if disabledCheck.Name != "stun-nat" || disabledCheck.Status != "skip" {
		t.Fatalf("checkSTUNNAT(disabled) = %+v, want name=stun-nat status=skip", disabledCheck)
	}

	noWTCheck := checkSTUNNAT("")
	if noWTCheck.Name != "stun-nat" || noWTCheck.Status != "skip" {
		t.Fatalf("checkSTUNNAT(empty wtListen) = %+v, want status=skip", noWTCheck)
	}

	checks := RunDoctorChecks(":99", WebTransportDefaultListenAddr)
	found := false
	for _, c := range checks {
		if c.Name == "stun-nat" {
			found = true
			if c.Status != "ok" && c.Status != "warn" && c.Status != "skip" {
				t.Fatalf("unexpected stun-nat doctor status: %+v", c)
			}
		}
	}
	if !found {
		t.Fatalf("RunDoctorChecks missing stun-nat check: %+v", checks)
	}
}
