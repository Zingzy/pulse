package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

const (
	// WebTransportDefaultPort is the default UDP/QUIC port for HTTP/3 WebTransport.
	WebTransportDefaultPort = 18775

	// WebTransportDefaultListenAddr is the default UDP/QUIC listen address for HTTP/3 WebTransport.
	WebTransportDefaultListenAddr = "0.0.0.0:18775"

	// WebTransportMaxCertValidity enforces the W3C WebTransport serverCertificateHashes ceiling (<= 14 days).
	WebTransportMaxCertValidity = 14 * 24 * time.Hour

	// WebTransportDefaultCertValidity uses 13 days so clock skew never crosses the 14-day W3C limit.
	WebTransportDefaultCertValidity = 13 * 24 * time.Hour

	// WebTransportMaxControlLineBytes bounds one NDJSON control line on the QUIC control stream.
	WebTransportMaxControlLineBytes = 4 * 1024 * 1024
)

// V8TransportHost is the narrow broadcaster contract required by WebTransportV8Server.
// *V8Broadcaster satisfies V8TransportHost directly.
type V8TransportHost interface {
	NextClientID() uint64
	BuildHello() HelloMessage
	AddClient(s V8FrameSink)
	RemoveClient(s V8FrameSink)
	OnClientFrameAck(clientID uint64, epoch, fid uint32)
	RequestKeyframe()
	NotifyActivity()
}

// V8ClipboardHost is optionally implemented by V8TransportHost (*V8Broadcaster) to handle
// incoming {t:"clip", text} control messages over HTTP/3 WebTransport.
type V8ClipboardHost interface {
	SetClipboardFromClient(clientID uint64, text string) error
}

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

func wtWriteAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

// GenerateWebTransportCert generates an ephemeral self-signed ECDSA P-256 X.509 certificate with
// validity strictly <= 14 days so browsers can connect via W3C WebTransport serverCertificateHashes
// with zero CA certificate and zero TURN relay.
func GenerateWebTransportCert(
	validity time.Duration,
	extraHosts ...string,
) (tls.Certificate, [32]byte, *x509.Certificate, error) {
	if validity <= 0 || validity > WebTransportMaxCertValidity {
		validity = WebTransportDefaultCertValidity
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, nil, fmt.Errorf("v8-wt: generate P-256 key: %w", err)
	}

	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, nil, fmt.Errorf("v8-wt: generate cert serial: %w", err)
	}

	notBefore := time.Now().UTC().Add(-1 * time.Minute)
	notAfter := notBefore.Add(validity)

	dnsSet := map[string]struct{}{"localhost": {}}
	ipList := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	ipSeen := map[string]struct{}{"127.0.0.1": {}, "::1": {}}

	for _, h := range extraHosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			k := ip.String()
			if _, ok := ipSeen[k]; !ok {
				ipSeen[k] = struct{}{}
				ipList = append(ipList, ip)
			}
			continue
		}
		dnsSet[h] = struct{}{}
	}
	dnsList := make([]string, 0, len(dnsSet))
	for d := range dnsSet {
		dnsList = append(dnsList, d)
	}

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "pulse-v8-gpu-webtransport",
			Organization: []string{"Pulse"},
		},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              dnsList,
		IPAddresses:           ipList,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, nil, fmt.Errorf("v8-wt: create certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(certDER)
	if err != nil {
		return tls.Certificate{}, [32]byte{}, nil, fmt.Errorf("v8-wt: parse certificate: %w", err)
	}
	sum := sha256.Sum256(certDER)

	tlsCert := tls.Certificate{
		Certificate: [][]byte{certDER},
		PrivateKey:  priv,
		Leaf:        leaf,
	}
	return tlsCert, sum, leaf, nil
}

// WebTransportInfoResponse is returned by `/wt-info` and `/wt-cert-hash`.
type WebTransportInfoResponse struct {
	Enabled       bool    `json:"enabled"`
	Hash          string  `json:"hash"`
	Port          int     `json:"port"`
	URL           string  `json:"url"`
	Algorithm     string  `json:"algorithm"`
	ExpiresAt     string  `json:"expires_at"`
	FEC           string  `json:"fec"`
	Token         string  `json:"token,omitempty"`
	PublicAddr    string  `json:"publicAddr,omitempty"`
	NATType       NATType `json:"natType,omitempty"`
	STUNRTTMs     float64 `json:"stunRttMs,omitempty"`
	PunchEndpoint string  `json:"punchEndpoint,omitempty"`
}

// WebTransportPunchRequest is the JSON request body accepted by `POST /wt-punch`.
type WebTransportPunchRequest struct {
	Addr string `json:"addr"`
}

// WebTransportPunchResponse is returned by `POST /wt-punch` after punching a peer UDP pinhole.
type WebTransportPunchResponse struct {
	OK         bool    `json:"ok"`
	Addr       string  `json:"addr"`
	ProbesSent int     `json:"probesSent"`
	PublicAddr string  `json:"publicAddr,omitempty"`
	NATType    NATType `json:"natType,omitempty"`
}

// WebTransportV8HelloMessage is sent as the initial NDJSON message on the bidi control stream.
type WebTransportV8HelloMessage struct {
	Type       string   `json:"t"`
	Codec      string   `json:"codec"`
	Profile    string   `json:"profile"`
	Chroma     string   `json:"chroma"`
	W          int      `json:"w"`
	H          int      `json:"h"`
	FPS        int      `json:"fps"`
	AllowInput bool     `json:"allow_input"`
	Audio      bool     `json:"audio"`
	Transport  string   `json:"transport"`
	ClientID   uint64   `json:"client_id"`
	Features   []string `json:"features"`
}

// WebTransportSessionStats reports live metrics for one WebTransport v8 GPU viewer session.
type WebTransportSessionStats struct {
	ClientID        uint64           `json:"client_id"`
	FramesSent      uint64           `json:"frames_sent"`
	FramesDropped   uint64           `json:"frames_dropped"`
	DatagramsSent   uint64           `json:"datagrams_sent"`
	DatagramErrors  uint64           `json:"datagram_errors"`
	ControlMsgsIn   uint64           `json:"control_msgs_in"`
	ControlMsgsOut  uint64           `json:"control_msgs_out"`
	AdaptiveLossPct float64          `json:"adaptive_loss_pct"`
	FEC             AdaptiveFECStats `json:"fec"`
	Pacer           PacerStats       `json:"pacer"`
}

// WebTransportStats reports aggregate telemetry for WebTransportV8Server.
type WebTransportStats struct {
	Enabled        bool   `json:"enabled"`
	Port           int    `json:"port"`
	CertHashBase64 string `json:"cert_hash_base64"`
	ActiveSessions int    `json:"active_sessions"`
	FramesSent     uint64 `json:"frames_sent"`
	DatagramsSent  uint64 `json:"datagrams_sent"`
}

type wtTypeProbe struct {
	Type string `json:"t"`
}

type wtAckMessage struct {
	Type    string `json:"t"`
	Epoch   uint32 `json:"epoch"`
	Ep      uint32 `json:"ep"`
	Fid     uint32 `json:"fid"`
	FrameID uint32 `json:"frame_id"`
}

type wtFECFeedbackMessage struct {
	Type           string  `json:"t"`
	FrameID        uint32  `json:"fid"`
	ShardsSent     int     `json:"shards_sent"`
	ShardsReceived int     `json:"shards_received"`
	ShardsLost     int     `json:"shards_lost"`
	MaxBurst       int     `json:"max_burst"`
	LossRate       float64 `json:"loss_rate"`
	LossPct        float64 `json:"loss_pct"`
	RTTMs          float64 `json:"rtt_ms"`
	JitterMs       float64 `json:"jitter_ms"`
	RecvBps        int64   `json:"recv_bps"`
	BitrateBps     int64   `json:"bitrate_bps"`
}

type wtInputWrapper struct {
	Type  string          `json:"t"`
	Event json.RawMessage `json:"ev,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

type wtQueuedV8Frame struct {
	rawWire []byte
	epoch   uint32
	frameID uint32
	flags   byte
	isKey   bool
	gen     uint64
}

var (
	_ V8FrameSink    = (*WebTransportV8Session)(nil)
	_ V8BinarySink   = (*WebTransportV8Session)(nil)
	_ V8PausableSink = (*WebTransportV8Session)(nil)
)

// WebTransportV8Session represents one connected HTTP/3 WebTransport v8 GPU viewer.
// It satisfies V8FrameSink for direct V8Broadcaster.AddClient wiring and encodes every
// 0x06 video frame through AdaptiveFECController (0x53 Blood Cauchy FEC + interleaving)
// and PacketPacer over QUIC datagrams.
type WebTransportV8Session struct {
	id          uint64
	wtSess      *webtransport.Session
	server      *WebTransportV8Server
	pacer       *PacketPacer
	adaptiveFEC *AdaptiveFECController

	ctx          context.Context
	cancel       context.CancelFunc
	frameCh      chan wtQueuedV8Frame
	textCh       chan string
	binaryCh     chan []byte
	closeOnce    sync.Once
	closedAt     atomic.Bool
	resyncNeeded atomic.Bool
	fallbackF    atomic.Uint32

	mu       sync.Mutex
	closed   bool
	paused   bool
	lossRate float64
	ctrlStr  *webtransport.Stream

	framesSent     atomic.Uint64
	framesDropped  atomic.Uint64
	datagramsSent  atomic.Uint64
	datagramErrors atomic.Uint64
	controlMsgsIn  atomic.Uint64
	controlMsgsOut atomic.Uint64
}

func newWebTransportV8Session(
	id uint64,
	wtSess *webtransport.Session,
	server *WebTransportV8Server,
	pacerCfg PacerConfig,
	fecCfg AdaptiveFECConfig,
	initialLossRate float64,
) *WebTransportV8Session {
	if math.IsNaN(initialLossRate) || initialLossRate < 0 {
		initialLossRate = 0
	}
	if initialLossRate > 0.5 {
		initialLossRate = 0.5
	}
	fec := NewAdaptiveFECController(fecCfg)
	if initialLossRate > 0 {
		lost := max(1, int(math.Ceil(initialLossRate*100.0)))
		fec.RecordFeedback(FECFeedback{
			ShardsSent: 100,
			ShardsLost: lost,
			MaxBurst:   max(1, int(math.Ceil(initialLossRate*10.0))),
		})
	}
	ctx, cancel := context.WithCancel(wtSess.Context())
	return &WebTransportV8Session{
		id:          id,
		wtSess:      wtSess,
		server:      server,
		pacer:       NewPacketPacer(pacerCfg),
		adaptiveFEC: fec,
		ctx:         ctx,
		cancel:      cancel,
		frameCh:     make(chan wtQueuedV8Frame, 4),
		textCh:      make(chan string, 128),
		binaryCh:    make(chan []byte, 32),
		lossRate:    initialLossRate,
	}
}

// ClientID satisfies V8FrameSink.
func (s *WebTransportV8Session) ClientID() uint64 {
	return s.id
}

// Pacer returns the session's BBR-style microsecond packet pacer.
func (s *WebTransportV8Session) Pacer() *PacketPacer {
	return s.pacer
}

// AdaptiveFEC returns the session's burst-aware Cauchy FEC controller.
func (s *WebTransportV8Session) AdaptiveFEC() *AdaptiveFECController {
	return s.adaptiveFEC
}

// SetLossRate updates the adaptive Cauchy FEC channel loss estimate (clamped to [0.0, 0.5]).
func (s *WebTransportV8Session) SetLossRate(lossRate float64) {
	if math.IsNaN(lossRate) || lossRate < 0 {
		lossRate = 0
	}
	if lossRate > 0.5 {
		lossRate = 0.5
	}
	s.mu.Lock()
	s.lossRate = lossRate
	s.mu.Unlock()
	if lossRate == 0 {
		s.adaptiveFEC.RecordAck(0, 10, 0)
	} else {
		lost := max(1, int(math.Ceil(lossRate*100.0)))
		s.adaptiveFEC.RecordFeedback(FECFeedback{
			ShardsSent: 100,
			ShardsLost: lost,
			MaxBurst:   max(1, int(math.Ceil(lossRate*10.0))),
		})
	}
}

// LossRate returns the current adaptive Cauchy FEC channel loss estimate.
func (s *WebTransportV8Session) LossRate() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lossRate
}

// SendFrame satisfies V8FrameSink. It queues a complete 0x06 wire frame for MTU-safe 0x53
// Adaptive Cauchy-FEC sharding and paced QUIC datagram delivery.
func (s *WebTransportV8Session) SendFrame(packet []byte, epoch uint32, isKey bool) bool {
	if len(packet) == 0 {
		return false
	}
	var fid uint32
	var flags byte
	if len(packet) >= WireHeaderLenV8 && packet[0] == WireMagicV8 {
		flags = packet[1]
		if epoch == 0 {
			epoch = binary.LittleEndian.Uint32(packet[6:10])
		}
		fid = binary.LittleEndian.Uint32(packet[10:14])
	} else {
		fid = s.fallbackF.Add(1)
	}
	return s.SendV8Frame(epoch, fid, flags, isKey, packet)
}

// SetPaused pauses or resumes video frame delivery for this WebTransport session.
func (s *WebTransportV8Session) SetPaused(paused bool) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.paused = paused
	s.resyncNeeded.Store(true)
	if paused {
		for {
			select {
			case <-s.frameCh:
				s.framesDropped.Add(1)
			default:
				goto drainedPause
			}
		}
	drainedPause:
		s.pacer.Preempt()
	}
	s.mu.Unlock()
}

// SendV8Frame queues a wire packet with explicit (epoch, frameID, flags, isKey) metadata.
func (s *WebTransportV8Session) SendV8Frame(epoch, frameID uint32, flags byte, isKey bool, rawWire []byte) bool {
	if len(rawWire) == 0 {
		return false
	}
	s.mu.Lock()
	if s.closed || s.paused {
		s.mu.Unlock()
		return false
	}
	gen := s.pacer.Generation()
	if isKey {
		for {
			select {
			case <-s.frameCh:
				s.framesDropped.Add(1)
			default:
				goto drained
			}
		}
	drained:
		gen = s.pacer.Preempt()
	}

	item := wtQueuedV8Frame{
		rawWire: rawWire,
		epoch:   epoch,
		frameID: frameID,
		flags:   flags,
		isKey:   isKey,
		gen:     gen,
	}
	queued := false
	select {
	case s.frameCh <- item:
		queued = true
	default:
		select {
		case <-s.frameCh:
			s.framesDropped.Add(1)
		default:
		}
		item.gen = s.pacer.Preempt()
		select {
		case s.frameCh <- item:
			queued = true
		default:
			s.framesDropped.Add(1)
		}
	}
	s.mu.Unlock()
	return queued
}

// SendText satisfies V8FrameSink by queuing one NDJSON control line onto the bidirectional
// QUIC control stream without blocking the caller.
func (s *WebTransportV8Session) SendText(text string) {
	if text == "" {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	select {
	case s.textCh <- text:
	default:
	}
	s.mu.Unlock()
}

// SendBinary queues a non-video binary packet (such as a 0x09 cursor shape packet)
// for delivery over QUIC datagram (<= MTU) or unidirectional stream (> MTU).
func (s *WebTransportV8Session) SendBinary(pkt []byte) {
	if len(pkt) == 0 {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	select {
	case s.binaryCh <- pkt:
	default:
		select {
		case <-s.binaryCh:
		default:
		}
		select {
		case s.binaryCh <- pkt:
		default:
		}
	}
	s.mu.Unlock()
}

// Close terminates the WebTransport session and all associated send/receive goroutines.
func (s *WebTransportV8Session) Close() {
	s.closeOnce.Do(func() {
		s.closedAt.Store(true)
		s.cancel()
		s.pacer.Preempt()

		s.mu.Lock()
		s.closed = true
		ctrl := s.ctrlStr
		s.ctrlStr = nil
		close(s.frameCh)
		close(s.textCh)
		close(s.binaryCh)
		s.mu.Unlock()

		if ctrl != nil {
			_ = ctrl.SetReadDeadline(time.Now())
			ctrl.CancelRead(0)
			_ = ctrl.Close()
		}
		if s.wtSess != nil {
			_ = s.wtSess.CloseWithError(0, "session closed")
		}
		s.pacer.Close()
	})
}

// Stats returns a thread-safe telemetry snapshot for this WebTransport v8 session.
func (s *WebTransportV8Session) Stats() WebTransportSessionStats {
	return WebTransportSessionStats{
		ClientID:        s.id,
		FramesSent:      s.framesSent.Load(),
		FramesDropped:   s.framesDropped.Load(),
		DatagramsSent:   s.datagramsSent.Load(),
		DatagramErrors:  s.datagramErrors.Load(),
		ControlMsgsIn:   s.controlMsgsIn.Load(),
		ControlMsgsOut:  s.controlMsgsOut.Load(),
		AdaptiveLossPct: s.LossRate() * 100.0,
		FEC:             s.adaptiveFEC.Stats(),
		Pacer:           s.pacer.Stats(),
	}
}

func (s *WebTransportV8Session) sendDatagram(pkt []byte) error {
	if s.closedAt.Load() {
		return context.Canceled
	}
	if err := s.wtSess.SendDatagram(pkt); err != nil {
		s.datagramErrors.Add(1)
		return err
	}
	s.datagramsSent.Add(1)
	if s.server != nil {
		s.server.datagramsSent.Add(1)
	}
	return nil
}

func (s *WebTransportV8Session) videoSendLoop() {
	needKey := true
	needKeyRequested := false
	var curEpoch uint32

	for item := range s.frameCh {
		if s.closedAt.Load() {
			return
		}
		if s.resyncNeeded.Load() {
			needKey = true
		}
		if item.isKey {
			curEpoch = item.epoch
			needKey = false
			needKeyRequested = false
			s.resyncNeeded.Store(false)
		} else if needKey || item.epoch != curEpoch {
			if needKey && !needKeyRequested && s.server != nil && s.server.host != nil {
				needKeyRequested = true
				go s.server.host.RequestKeyframe()
			}
			continue
		}

		if s.pacer.Generation() != item.gen {
			s.framesDropped.Add(1)
			continue
		}

		class := FECFrameNormal
		if item.isKey {
			class = FECFrameIDR
		} else if (item.flags & FlagV8IsPaintover) != 0 {
			class = FECFramePaintover
		}

		pkts, _, err := s.adaptiveFEC.EncodeFrameInterleaved(item.rawWire, item.epoch, item.frameID, class)
		if err != nil {
			log.Printf("pulse-v8-wt: fec encode error client=%d fid=%d len=%d: %v", s.id, item.frameID, len(item.rawWire), err)
			continue
		}
		if len(pkts) == 0 {
			continue
		}

		_, err = s.pacer.PaceBurstWithGen(s.ctx, item.gen, pkts, s.sendDatagram)
		if err != nil {
			if errors.Is(err, ErrPacerPreempted) {
				s.framesDropped.Add(1)
				continue
			}
			if errors.Is(err, context.Canceled) || s.closedAt.Load() {
				return
			}
			continue
		}
		s.framesSent.Add(1)
		if s.server != nil {
			s.server.framesSent.Add(1)
		}
	}
}

func (s *WebTransportV8Session) binarySendLoop() {
	for pkt := range s.binaryCh {
		if s.closedAt.Load() {
			return
		}
		if len(pkt) <= UDPFECMaxPacketBytes {
			_ = s.sendDatagram(pkt)
			continue
		}
		uni, err := s.wtSess.OpenUniStream()
		if err != nil {
			continue
		}
		_ = uni.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_ = wtWriteAll(uni, pkt)
		_ = uni.Close()
	}
}

func (s *WebTransportV8Session) controlWriterLoop(stream *webtransport.Stream) {
	var lineBuf bytes.Buffer
	for text := range s.textCh {
		if s.closedAt.Load() {
			return
		}
		lineBuf.Reset()
		lineBuf.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			lineBuf.WriteByte('\n')
		}
		if err := wtWriteAll(stream, lineBuf.Bytes()); err != nil {
			return
		}
		s.controlMsgsOut.Add(1)
	}
}

func (s *WebTransportV8Session) controlReaderLoop(stream *webtransport.Stream) {
	reader := bufio.NewReaderSize(stream, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 && len(trimmed) <= WebTransportMaxControlLineBytes {
				s.controlMsgsIn.Add(1)
				s.server.handleControlMessage(s, trimmed)
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *WebTransportV8Session) datagramReaderLoop() {
	for {
		data, err := s.wtSess.ReceiveDatagram(s.ctx)
		if err != nil {
			return
		}
		trimmed := bytes.TrimSpace(data)
		if len(trimmed) == 0 {
			continue
		}
		if trimmed[0] == '{' {
			s.controlMsgsIn.Add(1)
			s.server.handleControlMessage(s, trimmed)
			continue
		}
		if ev, ok := ParseBinaryInputMessage(data); ok {
			s.controlMsgsIn.Add(1)
			s.server.dispatchInputEvent(s, ev)
		}
	}
}

// WebTransportV8Config configures WebTransportV8Server for Pulse v8 GPU.
type WebTransportV8Config struct {
	ListenAddr           string
	PublicHost           string
	PacketConn           net.PacketConn
	STUNServers          []string
	DisableSTUN          bool
	NATKeepaliveInterval time.Duration
	CertValidity         time.Duration
	ExtraCertHosts       []string
	PacerConfig          PacerConfig
	FECConfig            AdaptiveFECConfig
	InitialLossRate      float64
	CheckOrigin          func(*http.Request) bool

	Auth     *TokenAuth
	Host     V8TransportHost
	Injector InputInjector

	BuildHello     func(clientID uint64) any
	OnAck          func(clientID uint64, epoch, fid uint32)
	OnKeyframe     func(clientID uint64)
	OnInput        func(clientID uint64, ev InputEvent)
	OnClipboard    func(clientID uint64, text string)
	OnControlEvent func(clientID uint64, raw []byte)
}

// WebTransportV8Server serves HTTP/3 WebTransport (`/wt`) over direct QUIC UDP using an
// ephemeral ECDSA P-256 certificate (<= 14-day validity), RFC 5389/7983 STUN/ICE NAT
// traversal, `/wt-info` (plus `/wt-cert-hash`), and `POST /wt-punch`.
type WebTransportV8Server struct {
	cfg      WebTransportV8Config
	auth     *TokenAuth
	host     V8TransportHost
	injector InputInjector

	tlsCert        tls.Certificate
	certHash       [32]byte
	certHashBase64 string
	certLeaf       *x509.Certificate

	wtServer *webtransport.Server

	mu           sync.Mutex
	udpConn      net.PacketConn
	stunConn     *StunDemuxConn
	earlyLn      *quic.EarlyListener
	serveCancel  context.CancelFunc
	serveWG      sync.WaitGroup
	natInfo      NATDiscoveryResult
	natReadyCh   chan struct{}
	natReadyOnce sync.Once
	port         int
	serveDone    chan struct{}
	started      bool
	sessions     map[uint64]*WebTransportV8Session
	sessionsWg   sync.WaitGroup
	nextLocalID  atomic.Uint64
	closeOnce    sync.Once

	framesSent    atomic.Uint64
	datagramsSent atomic.Uint64
}

// NewWebTransportV8Server initializes an HTTP/3 WebTransport server for Pulse v8 GPU with an
// ephemeral ECDSA P-256 certificate valid for <= 14 days (W3C serverCertificateHashes).
func NewWebTransportV8Server(cfg WebTransportV8Config) (*WebTransportV8Server, error) {
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = WebTransportDefaultListenAddr
	}
	if cfg.CheckOrigin == nil {
		cfg.CheckOrigin = func(_ *http.Request) bool { return true }
	}

	var host V8TransportHost
	if !isNilInterface(cfg.Host) {
		host = cfg.Host
	}
	var injector InputInjector
	if !isNilInterface(cfg.Injector) {
		injector = cfg.Injector
	}

	if cfg.PacerConfig.FPS <= 0 {
		if host != nil {
			if h := host.BuildHello(); h.FPS > 0 {
				cfg.PacerConfig.FPS = h.FPS
			}
		}
		if cfg.PacerConfig.FPS <= 0 {
			cfg.PacerConfig.FPS = PacerDefaultFPS
		}
	}

	extraHosts := append([]string(nil), cfg.ExtraCertHosts...)
	if cfg.PublicHost != "" {
		extraHosts = append(extraHosts, cfg.PublicHost)
	}
	tlsCert, certHash, certLeaf, err := GenerateWebTransportCert(cfg.CertValidity, extraHosts...)
	if err != nil {
		return nil, err
	}

	s := &WebTransportV8Server{
		cfg:            cfg,
		auth:           cfg.Auth,
		host:           host,
		injector:       injector,
		tlsCert:        tlsCert,
		certHash:       certHash,
		certHashBase64: base64.StdEncoding.EncodeToString(certHash[:]),
		certLeaf:       certLeaf,
		natInfo:        NATDiscoveryResult{NATType: NATTypeLocalOnly},
		natReadyCh:     make(chan struct{}),
		sessions:       make(map[uint64]*WebTransportV8Session),
	}

	h3Mux := http.NewServeMux()
	h3Mux.HandleFunc("/wt", s.handleWTUpgrade)
	h3Mux.HandleFunc("/wt-info", s.handleH3Info)
	h3Mux.HandleFunc("/wt-cert-hash", s.handleH3Info)
	h3Mux.HandleFunc("/wt-punch", s.HandlePunch)

	h3Server := &http3.Server{
		Addr:    cfg.ListenAddr,
		Handler: h3Mux,
		TLSConfig: &tls.Config{
			Certificates: []tls.Certificate{tlsCert},
			NextProtos:   []string{http3.NextProtoH3},
			MinVersion:   tls.VersionTLS13,
		},
		QUICConfig: &quic.Config{
			EnableDatagrams:                  true,
			EnableStreamResetPartialDelivery: true,
			MaxIdleTimeout:                   30 * time.Second,
			KeepAlivePeriod:                  10 * time.Second,
			HandshakeIdleTimeout:             5 * time.Second,
		},
		EnableDatagrams: true,
	}
	webtransport.ConfigureHTTP3Server(h3Server)

	s.wtServer = &webtransport.Server{
		H3:          h3Server,
		CheckOrigin: cfg.CheckOrigin,
	}
	// quirk: webtransport-go@v0.10.0 Close() consumes initOnce with a no-op if called before Serve(), leaving s.ctx nil and panicking in quic-go Accept(); prime initOnce now.
	_, _ = s.wtServer.Upgrade(nil, &http.Request{Method: http.MethodGet})

	if _, portStr, err := net.SplitHostPort(cfg.ListenAddr); err == nil {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
			s.port = p
		}
	}

	return s, nil
}

// CertHashSHA256 returns the raw 32-byte SHA-256 fingerprint of the DER leaf certificate.
func (s *WebTransportV8Server) CertHashSHA256() [32]byte {
	return s.certHash
}

// CertHashSHA256Base64 returns the standard base64-encoded SHA-256 fingerprint for Chrome's
// `new WebTransport(url, { serverCertificateHashes: [{ algorithm: "sha-256", value }] })`.
func (s *WebTransportV8Server) CertHashSHA256Base64() string {
	return s.certHashBase64
}

// CertLeaf returns the parsed ephemeral ECDSA P-256 X.509 leaf certificate.
func (s *WebTransportV8Server) CertLeaf() *x509.Certificate {
	return s.certLeaf
}

// Port returns the bound UDP port for QUIC/HTTP/3 WebTransport.
func (s *WebTransportV8Server) Port() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.port
}

// URL builds the WebTransport endpoint URL (`https://<host>:<port>/wt`).
func (s *WebTransportV8Server) URL(host string) string {
	host = strings.TrimSpace(host)
	if host == "" {
		host = s.cfg.PublicHost
	}
	if host == "" {
		host = "localhost"
	}
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	return "https://" + net.JoinHostPort(host, strconv.Itoa(s.Port())) + "/wt"
}

// NATInfo returns the most recent STUN NAT discovery result for this server's UDP socket.
func (s *WebTransportV8Server) NATInfo() NATDiscoveryResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.natInfo
}

// WaitNATDiscovery blocks until initial STUN discovery finishes or ctx is canceled.
func (s *WebTransportV8Server) WaitNATDiscovery(ctx context.Context) NATDiscoveryResult {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-s.natReadyCh:
	case <-ctx.Done():
	}
	return s.NATInfo()
}

// STUNConn returns the shared QUIC/STUN demultiplexing UDP socket once started.
func (s *WebTransportV8Server) STUNConn() *StunDemuxConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stunConn
}

// PunchPeer sends a burst of STUN hole-punching probes from the shared QUIC UDP socket toward peerAddr.
func (s *WebTransportV8Server) PunchPeer(ctx context.Context, peerAddr string) (int, error) {
	sc := s.STUNConn()
	if sc == nil {
		return 0, errors.New("v8-wt: server UDP socket not started")
	}
	return sc.PunchPeer(ctx, peerAddr)
}

func shouldRunSTUNDiscovery(cfg WebTransportV8Config, localAddr net.Addr) bool {
	if cfg.DisableSTUN || envBoolOr("PULSE_DISABLE_STUN", false) {
		return false
	}
	if len(cfg.STUNServers) > 0 {
		return true
	}
	if ua, ok := localAddr.(*net.UDPAddr); ok && ua != nil && ua.IP != nil && ua.IP.IsLoopback() {
		return false
	}
	if host, _, err := net.SplitHostPort(cfg.ListenAddr); err == nil {
		h := strings.TrimSpace(strings.Trim(host, "[]"))
		if h == "localhost" {
			return false
		}
		if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
			return false
		}
	}
	return true
}

func (s *WebTransportV8Server) handleH3Info(w http.ResponseWriter, r *http.Request) {
	if r != nil && r.Method == http.MethodOptions {
		s.HandleWTInfo(w, r)
		return
	}
	if s.auth != nil && s.auth.Enabled() {
		ok, _ := s.auth.AuthenticateRequest(r)
		if !ok {
			WriteUnauthorized(w, r)
			return
		}
	}
	s.HandleWTInfo(w, r)
}

// HandleWTInfo serves `/wt-info` (and `/wt-cert-hash`) returning cert hash, port, URL,
// FEC metadata, discovered NAT reflexive address/type, and hole-punching endpoint.
func (s *WebTransportV8Server) HandleWTInfo(w http.ResponseWriter, r *http.Request) {
	if r != nil && r.Method == http.MethodPost {
		s.HandlePunch(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
	w.Header().Set("Cache-Control", "no-store")
	if r != nil && r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	host := s.cfg.PublicHost
	if host == "" && r != nil {
		host = r.Host
	}
	nat := s.NATInfo()
	natType := nat.NATType
	if natType == "" {
		natType = NATTypeLocalOnly
	}
	resp := WebTransportInfoResponse{
		Enabled:       true,
		Hash:          s.certHashBase64,
		Port:          s.Port(),
		URL:           s.URL(host),
		Algorithm:     "sha-256",
		ExpiresAt:     s.certLeaf.NotAfter.UTC().Format(time.RFC3339),
		FEC:           "cauchy-0x53-blood-wasm",
		PublicAddr:    nat.PublicAddr,
		NATType:       natType,
		STUNRTTMs:     nat.STUNRTTMs,
		PunchEndpoint: "/wt-punch",
	}
	if s.auth != nil && s.auth.Enabled() {
		resp.Token = s.auth.Token()
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// HandlePunch serves authenticated `POST /wt-punch` (`{"addr":"ip:port"}`) to punch a
// server-side NAT pinhole from the shared QUIC UDP socket toward a remote client's reflexive address.
func (s *WebTransportV8Server) HandlePunch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if s.auth != nil && s.auth.Enabled() {
		if ok, _ := s.auth.AuthenticateRequest(r); !ok {
			WriteUnauthorized(w, r)
			return
		}
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST, OPTIONS")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = w.Write([]byte(`{"error":"method_not_allowed"}` + "\n"))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_body"}` + "\n"))
		return
	}
	var req WebTransportPunchRequest
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Addr) == "" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"missing_or_invalid_addr"}` + "\n"))
		return
	}

	if s.STUNConn() == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"server_not_started"}` + "\n"))
		return
	}

	probes, err := s.PunchPeer(r.Context(), req.Addr)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
		return
	}
	nat := s.NATInfo()
	_ = json.NewEncoder(w).Encode(WebTransportPunchResponse{
		OK:         true,
		Addr:       strings.TrimSpace(req.Addr),
		ProbesSent: probes,
		PublicAddr: nat.PublicAddr,
		NATType:    nat.NATType,
	})
}

// Start binds the UDP socket wrapped in StunDemuxConn and starts the QUIC listener
// synchronously (so Port() and /wt-info are immediately accurate), launching both the
// QUIC accept loop and non-blocking background STUN NAT discovery + keepalive.
func (s *WebTransportV8Server) Start() error {
	var rawConn net.PacketConn
	if s.cfg.PacketConn != nil {
		rawConn = s.cfg.PacketConn
	} else {
		udpAddr, err := net.ResolveUDPAddr("udp", s.cfg.ListenAddr)
		if err != nil {
			return fmt.Errorf("v8-wt: resolve udp %s: %w", s.cfg.ListenAddr, err)
		}
		udpConn, err := net.ListenUDP("udp", udpAddr)
		if err != nil {
			return fmt.Errorf("v8-wt: listen udp %s: %w", s.cfg.ListenAddr, err)
		}
		rawConn = udpConn
	}

	demuxConn, ok := rawConn.(*StunDemuxConn)
	if !ok {
		demuxConn = NewStunDemuxConn(rawConn)
	}
	demuxConn.MarkManagedByQUIC()

	quicConf := s.wtServer.H3.QUICConfig.Clone()
	quicConf.EnableDatagrams = true
	quicConf.EnableStreamResetPartialDelivery = true
	earlyLn, err := quic.ListenEarly(demuxConn, s.wtServer.H3.TLSConfig, quicConf)
	if err != nil {
		_ = demuxConn.Close()
		return fmt.Errorf("v8-wt: listen quic %s: %w", s.cfg.ListenAddr, err)
	}

	serveCtx, serveCancel := context.WithCancel(context.Background())

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		serveCancel()
		_ = earlyLn.Close()
		_ = demuxConn.Close()
		return errors.New("v8-wt: server already started")
	}
	s.udpConn = demuxConn
	s.stunConn = demuxConn
	s.earlyLn = earlyLn
	s.serveCancel = serveCancel
	if local, ok := demuxConn.LocalAddr().(*net.UDPAddr); ok {
		s.port = local.Port
	}
	done := make(chan struct{})
	s.serveDone = done
	s.started = true
	s.mu.Unlock()

	if shouldRunSTUNDiscovery(s.cfg, demuxConn.LocalAddr()) {
		s.serveWG.Add(1)
		go func() {
			defer s.serveWG.Done()
			res := demuxConn.DiscoverNAT(serveCtx, s.cfg.STUNServers, DefaultSTUNTimeout)
			s.mu.Lock()
			s.natInfo = res
			s.mu.Unlock()
			s.natReadyOnce.Do(func() { close(s.natReadyCh) })

			if res.PublicAddr != "" {
				log.Printf("pulse-v8-wt: STUN NAT discovery public=%s nat=%s rtt=%.2fms", res.PublicAddr, res.NATType, res.STUNRTTMs)
			}
			if res.PrimaryServer != "" && res.NATType != NATTypeLocalOnly && serveCtx.Err() == nil {
				demuxConn.RunKeepalive(serveCtx, res.PrimaryServer, s.cfg.NATKeepaliveInterval, func(mapped string, rttMs float64) {
					s.mu.Lock()
					s.natInfo.PublicAddr = mapped
					s.natInfo.STUNRTTMs = rttMs
					s.mu.Unlock()
				})
			}
		}()
	} else {
		s.natReadyOnce.Do(func() { close(s.natReadyCh) })
	}

	go func() {
		defer close(done)
		for {
			qconn, acceptErr := earlyLn.Accept(serveCtx)
			if acceptErr != nil {
				if !errors.Is(acceptErr, context.Canceled) && !errors.Is(acceptErr, net.ErrClosed) && !errors.Is(acceptErr, quic.ErrServerClosed) {
					log.Printf("pulse-v8-wt: serve loop ended: %v", acceptErr)
				}
				return
			}
			s.serveWG.Add(1)
			go func(qc *quic.Conn) {
				defer s.serveWG.Done()
				if err := s.wtServer.ServeQUICConn(qc); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
					log.Printf("pulse-v8-wt: quic conn ended: %v", err)
				}
			}(qconn)
		}
	}()
	return nil
}

// Close shuts down the HTTP/3 WebTransport server, every active session, and the UDP socket.
func (s *WebTransportV8Server) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		list := make([]*WebTransportV8Session, 0, len(s.sessions))
		for id, sess := range s.sessions {
			list = append(list, sess)
			delete(s.sessions, id)
		}
		done := s.serveDone
		conn := s.udpConn
		earlyLn := s.earlyLn
		serveCancel := s.serveCancel
		s.mu.Unlock()

		if serveCancel != nil {
			serveCancel()
		}
		s.natReadyOnce.Do(func() { close(s.natReadyCh) })
		if earlyLn != nil {
			_ = earlyLn.Close()
		}
		if done != nil {
			<-done
		}

		for _, sess := range list {
			s.unregisterSession(sess)
			sess.Close()
		}

		closeErr = s.wtServer.Close()
		s.serveWG.Wait()
		if conn != nil {
			_ = conn.Close()
		}
		s.sessionsWg.Wait()
	})
	return closeErr
}

// BroadcastFrame fans out one 0x06 wire frame to every connected WebTransport session.
func (s *WebTransportV8Server) BroadcastFrame(packet []byte, epoch uint32, isKey bool) {
	s.mu.Lock()
	if len(s.sessions) == 0 {
		s.mu.Unlock()
		return
	}
	list := make([]*WebTransportV8Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		list = append(list, sess)
	}
	s.mu.Unlock()

	for _, sess := range list {
		sess.SendFrame(packet, epoch, isKey)
	}
}

// BroadcastBinary fans out one non-video binary packet (e.g. 0x09 cursor) to every session.
func (s *WebTransportV8Server) BroadcastBinary(pkt []byte) {
	if len(pkt) == 0 {
		return
	}
	s.mu.Lock()
	if len(s.sessions) == 0 {
		s.mu.Unlock()
		return
	}
	list := make([]*WebTransportV8Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		list = append(list, sess)
	}
	s.mu.Unlock()

	for _, sess := range list {
		sess.SendBinary(pkt)
	}
}

// BroadcastText fans out one NDJSON control message to every session.
func (s *WebTransportV8Server) BroadcastText(text string) {
	if text == "" {
		return
	}
	s.mu.Lock()
	if len(s.sessions) == 0 {
		s.mu.Unlock()
		return
	}
	list := make([]*WebTransportV8Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		list = append(list, sess)
	}
	s.mu.Unlock()

	for _, sess := range list {
		sess.SendText(text)
	}
}

// SessionCount returns the number of currently connected WebTransport sessions.
func (s *WebTransportV8Server) SessionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// Session returns the active session by clientID, if connected.
func (s *WebTransportV8Server) Session(clientID uint64) (*WebTransportV8Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[clientID]
	return sess, ok
}

// Stats returns aggregate HTTP/3 WebTransport server telemetry.
func (s *WebTransportV8Server) Stats() WebTransportStats {
	return WebTransportStats{
		Enabled:        true,
		Port:           s.Port(),
		CertHashBase64: s.certHashBase64,
		ActiveSessions: s.SessionCount(),
		FramesSent:     s.framesSent.Load(),
		DatagramsSent:  s.datagramsSent.Load(),
	}
}

func (s *WebTransportV8Server) nextClientID() uint64 {
	if s.host != nil {
		return s.host.NextClientID()
	}
	return s.nextLocalID.Add(1)
}

func (s *WebTransportV8Server) buildHelloJSON(clientID uint64) string {
	if s.cfg.BuildHello != nil {
		if custom := s.cfg.BuildHello(clientID); custom != nil {
			if raw, err := json.Marshal(custom); err == nil {
				return string(raw)
			}
		}
	}
	base := HelloMessage{
		Type:    "hello",
		Codec:   CodecHEVC444HW,
		Profile: ProfileHEVC444HW,
		Chroma:  string(Chroma444),
		W:       1920,
		H:       1080,
		FPS:     s.cfg.PacerConfig.FPS,
	}
	if s.host != nil {
		base = s.host.BuildHello()
		if base.Type == "" {
			base.Type = "hello"
		}
	}
	msg := WebTransportV8HelloMessage{
		Type:       base.Type,
		Codec:      base.Codec,
		Profile:    base.Profile,
		Chroma:     base.Chroma,
		W:          base.W,
		H:          base.H,
		FPS:        base.FPS,
		AllowInput: base.AllowInput,
		Audio:      base.Audio,
		Transport:  "webtransport-h3-quic",
		ClientID:   clientID,
		Features: []string{
			"webtransport_h3",
			"adaptive_cauchy_fec_0x53",
			"blood_fec_wasm",
			"bbr_pacer",
			"scroll_timewarp_ack",
			"cursor_0x09",
			"audio_0x04",
			"audio_0x04_opus",
			"audio_0x04_pcm16",
			"clipboard_sync",
		},
	}
	raw, _ := json.Marshal(msg)
	return string(raw)
}

func (s *WebTransportV8Server) registerSession(sess *WebTransportV8Session) {
	if s.host != nil {
		s.host.AddClient(sess)
	}
}

func (s *WebTransportV8Server) unregisterSession(sess *WebTransportV8Session) {
	if s.host != nil {
		s.host.RemoveClient(sess)
	}
}

func (s *WebTransportV8Server) echoScrollAck(sess *WebTransportV8Session, ev InputEvent) {
	if sess == nil {
		return
	}
	if seq := ev.EffectiveScrollSeq(); seq > 0 {
		if b, ok := s.host.(*V8Broadcaster); ok && b != nil {
			b.EchoScrollAck(sess, ev)
			return
		}
		w, h := 0, 0
		if s.host != nil {
			hello := s.host.BuildHello()
			w, h = hello.W, hello.H
		}
		sess.SendText(BuildScrollAckWithBoundsJSON(seq, ev.DX, ev.DY, w, h))
	}
}

func (s *WebTransportV8Server) dispatchInputEvent(sess *WebTransportV8Session, ev InputEvent) {
	if s.cfg.OnInput != nil {
		s.cfg.OnInput(sess.id, ev)
	}
	switch ev.Type {
	case "m":
		if s.injector != nil {
			s.injector.Move(ev.X, ev.Y)
		}
	case "b":
		if s.injector != nil {
			s.injector.Button(ev.Button, ev.Down, ev.X, ev.Y)
		}
	case "w":
		if s.injector != nil {
			s.injector.Wheel(int(math.Round(ev.DX)), int(math.Round(ev.DY)))
		}
		s.echoScrollAck(sess, ev)
	case "wp":
		if s.injector != nil {
			s.injector.WheelPixels(ev.X > 0 || ev.Y > 0, ev.X, ev.Y, ev.DX, ev.DY)
		}
		s.echoScrollAck(sess, ev)
	case "k":
		if s.injector != nil {
			s.injector.Key(ev.Keysym, ev.Down)
		}
	case "paste":
		if s.injector != nil {
			s.injector.Paste(ev.Text)
		}
	case "release":
		if s.injector != nil {
			s.injector.ReleaseAll()
		}
	default:
		return
	}
	if s.host != nil {
		s.host.NotifyActivity()
	}
}

func (s *WebTransportV8Server) handleControlMessage(sess *WebTransportV8Session, raw []byte) {
	if s.cfg.OnControlEvent != nil {
		s.cfg.OnControlEvent(sess.id, raw)
	}

	var probe wtTypeProbe
	if json.Unmarshal(raw, &probe) != nil {
		return
	}

	switch probe.Type {
	case "ack":
		var msg wtAckMessage
		if json.Unmarshal(raw, &msg) != nil {
			return
		}
		epoch := msg.Epoch
		if epoch == 0 {
			epoch = msg.Ep
		}
		fid := msg.Fid
		if fid == 0 {
			fid = msg.FrameID
		}
		if s.host != nil {
			s.host.OnClientFrameAck(sess.id, epoch, fid)
		}
		if s.cfg.OnAck != nil {
			s.cfg.OnAck(sess.id, epoch, fid)
		}

	case "kf", "nack":
		if s.host != nil {
			s.host.RequestKeyframe()
		}
		if s.cfg.OnKeyframe != nil {
			s.cfg.OnKeyframe(sess.id)
		}

	case "pause":
		sess.SetPaused(true)
		if b, ok := s.host.(*V8Broadcaster); ok && b != nil {
			b.PauseClient(sess.id)
		}

	case "resume":
		sess.SetPaused(false)
		if b, ok := s.host.(*V8Broadcaster); ok && b != nil {
			b.ResumeClient(sess.id)
		} else if s.host != nil {
			s.host.RequestKeyframe()
		}
		if s.cfg.OnKeyframe != nil {
			s.cfg.OnKeyframe(sess.id)
		}

	case "resize":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) == nil {
			if b, ok := s.host.(*V8Broadcaster); ok && b != nil {
				rw, rh := ev.ResizeDimensions()
				b.HandleClientResize(sess.id, rw, rh)
			}
		}

	case "caps":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) == nil {
			if b, ok := s.host.(*V8Broadcaster); ok && b != nil {
				b.HandleClientCaps(sess.id, ev.H264444, ev.HEVC444)
			}
		}

	case "ping":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) == nil {
			sess.SendText(BuildPongJSON(ev.TS))
		}

	case "clip":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		if txt := ev.ClipboardText(); txt != "" {
			if ch, ok := s.host.(V8ClipboardHost); ok {
				_ = ch.SetClipboardFromClient(sess.id, txt)
			}
			if s.cfg.OnClipboard != nil {
				s.cfg.OnClipboard(sess.id, txt)
			}
		}

	case "punch":
		var msg struct {
			Addr string `json:"addr"`
		}
		if json.Unmarshal(raw, &msg) != nil || strings.TrimSpace(msg.Addr) == "" {
			return
		}
		targetAddr := strings.TrimSpace(msg.Addr)
		go func() {
			pCtx, cancel := context.WithTimeout(sess.ctx, 2*time.Second)
			defer cancel()
			probes, pErr := s.PunchPeer(pCtx, targetAddr)
			ack := map[string]any{
				"t":          "punch_ack",
				"ok":         pErr == nil,
				"addr":       targetAddr,
				"probesSent": probes,
			}
			if pErr != nil {
				ack["error"] = pErr.Error()
			}
			if encoded, err := json.Marshal(ack); err == nil {
				sess.SendText(string(encoded))
			}
		}()

	case "fec_feedback", "fec_ack", "fec_nack":
		var msg wtFECFeedbackMessage
		if json.Unmarshal(raw, &msg) != nil {
			return
		}
		lossRate := msg.LossRate
		if lossRate == 0 && msg.LossPct > 0 {
			lossRate = msg.LossPct / 100.0
		}
		if lossRate == 0 && msg.ShardsSent > 0 && msg.ShardsLost > 0 {
			lossRate = float64(msg.ShardsLost) / float64(msg.ShardsSent)
		}
		recvBps := msg.RecvBps
		if recvBps == 0 {
			recvBps = msg.BitrateBps
		}
		if msg.ShardsSent > 0 || msg.ShardsLost > 0 {
			sess.adaptiveFEC.RecordFeedback(FECFeedback{
				FrameID:        msg.FrameID,
				ShardsSent:     msg.ShardsSent,
				ShardsReceived: msg.ShardsReceived,
				ShardsLost:     msg.ShardsLost,
				MaxBurst:       msg.MaxBurst,
				RTTMs:          msg.RTTMs,
				JitterMs:       msg.JitterMs,
			})
			sess.mu.Lock()
			sess.lossRate = math.Min(0.5, math.Max(0, lossRate))
			sess.mu.Unlock()
		} else {
			sess.SetLossRate(lossRate)
		}
		sess.pacer.OnLossFeedback(lossRate, msg.RTTMs, recvBps)

	case "input":
		var wrap wtInputWrapper
		if json.Unmarshal(raw, &wrap) != nil {
			return
		}
		inner := wrap.Event
		if len(inner) == 0 {
			inner = wrap.Input
		}
		if len(inner) > 0 {
			var ev InputEvent
			if json.Unmarshal(inner, &ev) == nil {
				s.dispatchInputEvent(sess, ev)
			}
		}

	case "m", "b", "w", "wp", "k", "paste", "release":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		s.dispatchInputEvent(sess, ev)
	}
}

func (s *WebTransportV8Server) handleWTUpgrade(w http.ResponseWriter, r *http.Request) {
	if s.auth != nil && s.auth.Enabled() {
		ok, _ := s.auth.AuthenticateRequest(r)
		if !ok {
			WriteUnauthorized(w, r)
			return
		}
	}

	wtSess, err := s.wtServer.Upgrade(w, r)
	if err != nil {
		log.Printf("pulse-v8-wt: upgrade error from %s: %v", r.RemoteAddr, err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	s.sessionsWg.Add(1)
	defer s.sessionsWg.Done()

	cid := s.nextClientID()
	sess := newWebTransportV8Session(cid, wtSess, s, s.cfg.PacerConfig, s.cfg.FECConfig, s.cfg.InitialLossRate)

	openCtx, openCancel := context.WithTimeout(sess.ctx, 5*time.Second)
	ctrlStr, err := wtSess.OpenStreamSync(openCtx)
	openCancel()
	if err != nil {
		log.Printf("pulse-v8-wt: open control stream error client=%d: %v", cid, err)
		sess.Close()
		return
	}
	sess.mu.Lock()
	sess.ctrlStr = ctrlStr
	sess.mu.Unlock()

	s.mu.Lock()
	s.sessions[cid] = sess
	s.mu.Unlock()

	sess.SendText(s.buildHelloJSON(cid))
	s.registerSession(sess)

	log.Printf("pulse-v8-wt: HTTP/3 WebTransport session open client=%d remote=%s mtu<=%dB", cid, wtSess.RemoteAddr(), UDPFECMaxPacketBytes)

	var wg sync.WaitGroup
	wg.Add(6)

	go func() {
		defer wg.Done()
		sess.videoSendLoop()
	}()
	go func() {
		defer wg.Done()
		sess.binarySendLoop()
	}()
	go func() {
		defer wg.Done()
		sess.controlWriterLoop(ctrlStr)
	}()
	go func() {
		defer wg.Done()
		sess.controlReaderLoop(ctrlStr)
	}()
	go func() {
		defer wg.Done()
		sess.datagramReaderLoop()
	}()

	go func() {
		defer wg.Done()
		var clientStreamsWg sync.WaitGroup
		defer clientStreamsWg.Wait()
		for {
			cStr, err := wtSess.AcceptStream(sess.ctx)
			if err != nil {
				return
			}
			clientStreamsWg.Add(1)
			go func(str *webtransport.Stream) {
				defer clientStreamsWg.Done()
				done := make(chan struct{})
				go func() {
					select {
					case <-sess.ctx.Done():
						_ = str.SetReadDeadline(time.Now())
					case <-done:
					}
				}()
				sess.controlReaderLoop(str)
				close(done)
			}(cStr)
		}
	}()

	<-sess.ctx.Done()

	s.mu.Lock()
	if cur, ok := s.sessions[cid]; ok && cur == sess {
		delete(s.sessions, cid)
	}
	s.mu.Unlock()

	s.unregisterSession(sess)
	sess.Close()
	wg.Wait()

	if s.injector != nil {
		s.injector.ReleaseAll()
	}
	log.Printf("pulse-v8-wt: HTTP/3 WebTransport session closed client=%d", cid)
}
