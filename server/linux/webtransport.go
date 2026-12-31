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
// *V8Broadcaster satisfies V8TransportHost out of the box without modification.
type V8TransportHost interface {
	NextClientID() uint64
	BuildHello() HelloMessage
	AddClient(s V8FrameSink)
	RemoveClient(s V8FrameSink)
	OnClientFrameAck(clientID uint64, epoch, fid uint32)
	RequestKeyframe()
	NotifyActivity()
}

// V8ScrollAckHost is optionally satisfied by hosts (such as *V8Broadcaster) that emit
// scrollAck messages for 120 Hz client-side Scroll Timewarp reconciliation.
type V8ScrollAckHost interface {
	RecordPendingScroll(clientID uint64, seq uint64, dx, dy float64)
}

// V8RecoveryHost is optionally satisfied by hosts (such as *V8Broadcaster) that support
// rolling H.264 intra-refresh and LTR DPB recovery without hard IDR spikes.
type V8RecoveryHost interface {
	IntraRefresh() bool
	RequestRecovery(clientID uint64, ackedFrameID uint32)
}

// V8CapsHost is optionally satisfied by hosts that support client chroma capability negotiation.
type V8CapsHost interface {
	SetClientCaps(clientID uint64, supports444 bool)
}

// V8PauseHost is optionally satisfied by hosts that support per-client flow-control pause/resume.
type V8PauseHost interface {
	SetClientPaused(clientID uint64, paused bool)
}

// BoolPtr returns a pointer to v for optional boolean config fields.
func BoolPtr(v bool) *bool {
	return &v
}

// V8InputSink decouples X11 input injection from WebTransportV8Server.
// *XInputInjector satisfies V8InputSink directly.
type V8InputSink interface {
	Move(nx, ny float64)
	Button(button byte, down bool, nx, ny float64)
	Wheel(dx, dy int)
	WheelPixels(hasPos bool, nx, ny, dxPx, dyPx float64)
	Key(keysym uint32, down bool)
	Paste(text string)
	ReleaseAll()
}

// V8TextSource subscribes text consumers to cursor or status updates.
// *XWatcher satisfies V8TextSource directly.
type V8TextSource interface {
	SubscribeText(s TextSender)
	UnsubscribeText(s TextSender)
}

// V8SemanticTarget decouples semantic bridge subscription and pointer notifications.
// *SemanticBridge satisfies V8SemanticTarget directly.
type V8SemanticTarget interface {
	Subscribe(s TextSender)
	Unsubscribe(s TextSender)
	UpdatePointerNorm(nx, ny float64)
	NotifyInputActivity()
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
			CommonName:   "pulse-v8-webtransport",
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

// WebTransportCertHashResponse is returned by `/wt-cert-hash` and `/wt-info`.
type WebTransportCertHashResponse struct {
	Hash          string  `json:"hash"`
	Port          int     `json:"port"`
	URL           string  `json:"url"`
	Algorithm     string  `json:"algorithm"`
	ExpiresAt     string  `json:"expires_at"`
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
	Audio      bool     `json:"audio"`
	AllowInput bool     `json:"allow_input"`
	Transport  string   `json:"transport"`
	ClientID   uint64   `json:"client_id"`
	Features   []string `json:"features"`
}

// WebTransportClipboardMessage is the NDJSON envelope for `clip` bidirectional clipboard sync.
type WebTransportClipboardMessage struct {
	Type string `json:"t"`
	Op   string `json:"op,omitempty"`
	Text string `json:"text"`
	MIME string `json:"mime,omitempty"`
}

// WebTransportResizeMessage is the NDJSON envelope for client->server `resize` requests.
type WebTransportResizeMessage struct {
	Type   string  `json:"t"`
	W      int     `json:"w,omitempty"`
	H      int     `json:"h,omitempty"`
	Width  int     `json:"width,omitempty"`
	Height int     `json:"height,omitempty"`
	DPR    float64 `json:"dpr,omitempty"`
}

// WebTransportSessionStats reports live metrics for one WebTransport v8 viewer session.
type WebTransportSessionStats struct {
	ClientID        uint64           `json:"client_id"`
	FramesSent      uint64           `json:"frames_sent"`
	FramesDropped   uint64           `json:"frames_dropped"`
	DatagramsSent   uint64           `json:"datagrams_sent"`
	DatagramErrors  uint64           `json:"datagram_errors"`
	AudioFramesSent uint64           `json:"audio_frames_sent"`
	ControlMsgsIn   uint64           `json:"control_msgs_in"`
	ControlMsgsOut  uint64           `json:"control_msgs_out"`
	AdaptiveLossPct float64          `json:"adaptive_loss_pct"`
	FEC             AdaptiveFECStats `json:"fec"`
	Pacer           PacerStats       `json:"pacer"`
}

// WebTransportStats reports aggregate telemetry for WebTransportV8Server.
type WebTransportStats struct {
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
	Type       string  `json:"t"`
	FrameID    uint32  `json:"fid,omitempty"`
	LossRate   float64 `json:"loss_rate"`
	LossPct    float64 `json:"loss_pct"`
	RTTMs      float64 `json:"rtt_ms"`
	RecvBps    int64   `json:"recv_bps"`
	BitrateBps int64   `json:"bitrate_bps"`
	ShardsSent int     `json:"shards_sent,omitempty"`
	ShardsLost int     `json:"shards_lost,omitempty"`
	MaxBurst   int     `json:"max_burst,omitempty"`
}

type wtNackMessage struct {
	Type       string  `json:"t"`
	Epoch      uint32  `json:"epoch"`
	Ep         uint32  `json:"ep"`
	Fid        uint32  `json:"fid"`
	FrameID    uint32  `json:"frame_id"`
	AckedFid   uint32  `json:"acked_fid"`
	ShardsSent int     `json:"shards_sent"`
	ShardsLost int     `json:"shards_lost"`
	MaxBurst   int     `json:"max_burst"`
	RTTMs      float64 `json:"rtt_ms"`
}

type wtKFMessage struct {
	Type     string `json:"t"`
	Fid      uint32 `json:"fid"`
	FrameID  uint32 `json:"frame_id"`
	AckedFid uint32 `json:"acked_fid"`
	Force    bool   `json:"force"`
}

type wtSentShardInfo struct {
	totalShards int
	sentAt      time.Time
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
	isKey   bool
	gen     uint64
}

var (
	_ V8FrameSink  = (*WebTransportV8Session)(nil)
	_ V8CursorSink = (*WebTransportV8Session)(nil)
	_ TextSender   = (*WebTransportV8Session)(nil)
	_ AudioSink    = (*WebTransportV8Session)(nil)
)

// WebTransportV8Session represents one connected HTTP/3 WebTransport v8 viewer.
// It satisfies V8FrameSink (for direct V8Broadcaster.AddClient wiring), V8CursorSink (for
// 0x09 binary hardware cursor frames), TextSender (for clipboard/scrollAck/semantic NDJSON),
// and AudioSink (for 0x04 audio).
type WebTransportV8Session struct {
	id          uint64
	wtSess      *webtransport.Session
	server      *WebTransportV8Server
	pacer       *PacketPacer
	adaptiveFEC bool
	fec         *AdaptiveFECController

	ctx       context.Context
	cancel    context.CancelFunc
	frameCh   chan wtQueuedV8Frame
	textCh    chan string
	audioCh   chan []byte
	cursorCh  chan []byte
	closeOnce sync.Once
	closedAt  atomic.Bool
	fallbackF atomic.Uint32

	mu         sync.Mutex
	closed     bool
	lossRate   float64
	ctrlStr    *webtransport.Stream
	sentShards map[uint32]wtSentShardInfo
	sentOrder  []uint32

	framesSent      atomic.Uint64
	framesDropped   atomic.Uint64
	datagramsSent   atomic.Uint64
	datagramErrors  atomic.Uint64
	audioFramesSent atomic.Uint64
	controlMsgsIn   atomic.Uint64
	controlMsgsOut  atomic.Uint64
}

func newWebTransportV8Session(
	id uint64,
	wtSess *webtransport.Session,
	server *WebTransportV8Server,
	pacerCfg PacerConfig,
	initialLossRate float64,
	adaptiveFEC bool,
) *WebTransportV8Session {
	if initialLossRate < 0 {
		initialLossRate = 0
	}
	if !adaptiveFEC && initialLossRate == 0 {
		initialLossRate = UDPFECDefaultLossRate
	}
	if initialLossRate > 0.5 {
		initialLossRate = 0.5
	}
	var fecCtl *AdaptiveFECController
	if adaptiveFEC {
		fecCtl = NewAdaptiveFECController(AdaptiveFECConfig{})
		if initialLossRate > 0 {
			lost := max(1, int(math.Round(initialLossRate*100.0)))
			fecCtl.RecordNack(0, 100, lost, 1, 0)
		}
	}
	ctx, cancel := context.WithCancel(wtSess.Context())
	return &WebTransportV8Session{
		id:          id,
		wtSess:      wtSess,
		server:      server,
		pacer:       NewPacketPacer(pacerCfg),
		adaptiveFEC: adaptiveFEC,
		fec:         fecCtl,
		ctx:         ctx,
		cancel:      cancel,
		frameCh:     make(chan wtQueuedV8Frame, 4),
		textCh:      make(chan string, 128),
		audioCh:     make(chan []byte, 8),
		cursorCh:    make(chan []byte, 8),
		lossRate:    initialLossRate,
		sentShards:  make(map[uint32]wtSentShardInfo, 64),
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
}

// LossRate returns the current adaptive Cauchy FEC channel loss estimate.
func (s *WebTransportV8Session) LossRate() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lossRate
}

// SendFrame satisfies V8FrameSink. It queues a complete 0x06 wire frame for MTU-safe 0x53
// Cauchy-FEC sharding and paced QUIC datagram delivery. Keyframes immediately drain stale
// queued deltas and preempt any in-flight paced burst.
func (s *WebTransportV8Session) SendFrame(packet []byte, epoch uint32, isKey bool) bool {
	if len(packet) == 0 {
		return false
	}
	var fid uint32
	if len(packet) >= WireHeaderLenV8 && packet[0] == WireMagicV8 {
		if epoch == 0 {
			epoch = binary.LittleEndian.Uint32(packet[6:10])
		}
		fid = binary.LittleEndian.Uint32(packet[10:14])
	} else {
		fid = s.fallbackF.Add(1)
	}
	return s.SendV8Frame(epoch, fid, isKey, packet)
}

// SendV8Frame queues a wire packet with explicit (epoch, frameID, isKey) metadata.
func (s *WebTransportV8Session) SendV8Frame(epoch, frameID uint32, isKey bool, rawWire []byte) bool {
	if len(rawWire) == 0 {
		return false
	}
	s.mu.Lock()
	if s.closed {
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

// SendText satisfies V8FrameSink and TextSender by queuing one NDJSON control line onto the
// bidirectional QUIC control stream without blocking the caller.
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

// SendClipboard sends a `clip` NDJSON message to this viewer.
func (s *WebTransportV8Session) SendClipboard(text string) {
	raw, err := json.Marshal(WebTransportClipboardMessage{
		Type: "clip",
		Text: text,
	})
	if err == nil {
		s.SendText(string(raw))
	}
}

// SendAudioFrame satisfies AudioSink and queues one 0x04 framed audio packet.
func (s *WebTransportV8Session) SendAudioFrame(packet []byte) {
	if len(packet) == 0 {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	select {
	case s.audioCh <- packet:
	default:
		select {
		case <-s.audioCh:
		default:
		}
		select {
		case s.audioCh <- packet:
		default:
		}
	}
	s.mu.Unlock()
}

// SendCursor satisfies V8CursorSink and queues a 0x09 binary cursor shape packet for
// reliable 0-HoL unidirectional QUIC stream delivery.
func (s *WebTransportV8Session) SendCursor(packet []byte) {
	if len(packet) == 0 {
		return
	}
	cp := make([]byte, len(packet))
	copy(cp, packet)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	select {
	case s.cursorCh <- cp:
	default:
		select {
		case <-s.cursorCh:
		default:
		}
		select {
		case s.cursorCh <- cp:
		default:
		}
	}
	s.mu.Unlock()
}

func (s *WebTransportV8Session) recordSentFrameShards(frameID uint32, totalShards int, sentAt time.Time) {
	s.mu.Lock()
	if len(s.sentOrder) >= 128 {
		evict := s.sentOrder[0]
		s.sentOrder = s.sentOrder[1:]
		delete(s.sentShards, evict)
	}
	s.sentShards[frameID] = wtSentShardInfo{totalShards: totalShards, sentAt: sentAt}
	s.sentOrder = append(s.sentOrder, frameID)
	s.mu.Unlock()
}

func (s *WebTransportV8Session) lookupSentFrameShards(frameID uint32) (int, float64) {
	s.mu.Lock()
	info, ok := s.sentShards[frameID]
	s.mu.Unlock()
	if !ok {
		return 1, 0
	}
	rttMs := float64(time.Since(info.sentAt).Microseconds()) / 1000.0
	if rttMs < 0 {
		rttMs = 0
	}
	return max(1, info.totalShards), rttMs
}

// OnAck feeds a clean frame ACK into AdaptiveFECController so parity decays to 0% on clean links.
func (s *WebTransportV8Session) OnAck(frameID uint32) {
	if s.fec == nil {
		return
	}
	sent, rttMs := s.lookupSentFrameShards(frameID)
	s.fec.RecordAck(frameID, sent, rttMs)
}

// OnNack feeds a frame loss/burst NACK into AdaptiveFECController and PacketPacer.
func (s *WebTransportV8Session) OnNack(frameID uint32, sentShards, lostShards, maxBurst int, rttMs float64) {
	if sentShards <= 0 {
		tracked, trackedRTT := s.lookupSentFrameShards(frameID)
		sentShards = tracked
		if rttMs <= 0 {
			rttMs = trackedRTT
		}
	}
	if lostShards <= 0 {
		lostShards = 1
	}
	if lostShards > sentShards {
		sentShards = lostShards
	}
	if maxBurst <= 0 {
		maxBurst = lostShards
	}
	lossRate := float64(lostShards) / float64(max(1, sentShards))
	s.SetLossRate(lossRate)
	if s.fec != nil {
		s.fec.RecordNack(frameID, sentShards, lostShards, maxBurst, rttMs)
	}
	s.pacer.OnLossFeedback(lossRate, rttMs, 0)
}

// OnFECFeedback applies receiver loss/burst telemetry to AdaptiveFECController and PacketPacer.
func (s *WebTransportV8Session) OnFECFeedback(msg wtFECFeedbackMessage) {
	lossRate := msg.LossRate
	if lossRate == 0 && msg.LossPct > 0 {
		lossRate = msg.LossPct / 100.0
	}
	recvBps := msg.RecvBps
	if recvBps == 0 {
		recvBps = msg.BitrateBps
	}
	s.SetLossRate(lossRate)
	s.pacer.OnLossFeedback(lossRate, msg.RTTMs, recvBps)
	if s.fec == nil {
		return
	}
	if msg.ShardsSent > 0 || msg.ShardsLost > 0 {
		s.fec.RecordFeedback(FECFeedback{
			FrameID:    msg.FrameID,
			ShardsSent: msg.ShardsSent,
			ShardsLost: msg.ShardsLost,
			MaxBurst:   msg.MaxBurst,
			RTTMs:      msg.RTTMs,
		})
		return
	}
	if lossRate > 0 {
		lost := max(1, int(math.Round(lossRate*100.0)))
		burst := msg.MaxBurst
		if burst <= 0 {
			burst = 1
		}
		s.fec.RecordNack(msg.FrameID, 100, lost, burst, msg.RTTMs)
		return
	}
	s.fec.RecordAck(msg.FrameID, 10, msg.RTTMs)
}

// FECStats returns live adaptive Cauchy FEC statistics for this session.
func (s *WebTransportV8Session) FECStats() AdaptiveFECStats {
	if s.fec == nil {
		return AdaptiveFECStats{}
	}
	return s.fec.Stats()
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
		close(s.audioCh)
		close(s.cursorCh)
		s.mu.Unlock()

		if s.server != nil && s.fec != nil {
			st := s.fec.Stats()
			s.server.closedDataShards.Add(st.TotalDataShards)
			s.server.closedParityShards.Add(st.TotalParityShards)
		}

		if ctrl != nil {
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
		AudioFramesSent: s.audioFramesSent.Load(),
		ControlMsgsIn:   s.controlMsgsIn.Load(),
		ControlMsgsOut:  s.controlMsgsOut.Load(),
		AdaptiveLossPct: s.LossRate() * 100.0,
		FEC:             s.FECStats(),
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

func (s *WebTransportV8Session) classifyFrame(item wtQueuedV8Frame) FECFrameClass {
	if item.isKey {
		return FECFrameIDR
	}
	if len(item.rawWire) >= 2 && item.rawWire[0] == WireMagicV8 {
		flags := item.rawWire[1]
		if (flags & FlagV8IsKey) != 0 {
			return FECFrameIDR
		}
		if (flags & FlagV8IsPaintover) != 0 {
			return FECFramePaintover
		}
	}
	if s.server != nil && s.server.host != nil {
		if rh, ok := s.server.host.(V8RecoveryHost); ok && rh.IntraRefresh() {
			return FECFrameIntraRefresh
		}
	}
	return FECFrameNormal
}

func (s *WebTransportV8Session) videoSendLoop() {
	needKey := true
	needKeyRequested := false
	var curEpoch uint32

	for item := range s.frameCh {
		if s.closedAt.Load() {
			return
		}
		if item.isKey {
			curEpoch = item.epoch
			needKey = false
			needKeyRequested = false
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

		var pkts [][]byte
		var err error
		if s.adaptiveFEC && s.fec != nil {
			class := s.classifyFrame(item)
			var plan FECPlan
			pkts, plan, err = s.fec.EncodeFrameInterleaved(item.rawWire, item.epoch, item.frameID, class)
			if err == nil {
				s.recordSentFrameShards(item.frameID, plan.DataShards+plan.ParityShards, time.Now())
			}
		} else {
			parityRatio := ParityRatioForChannelLoss(s.LossRate())
			pkts, err = ChunkUDPFECFrame(item.rawWire, item.epoch, item.frameID, item.isKey, parityRatio)
			if err == nil {
				pkts = InterleaveShards(pkts)
				s.recordSentFrameShards(item.frameID, len(pkts), time.Now())
			}
		}
		if err != nil {
			log.Printf("v8-wt: chunk error client=%d fid=%d len=%d: %v", s.id, item.frameID, len(item.rawWire), err)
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

func (s *WebTransportV8Session) cursorSendLoop() {
	for pkt := range s.cursorCh {
		if s.closedAt.Load() {
			return
		}
		uni, err := s.wtSess.OpenUniStream()
		if err != nil {
			continue
		}
		_ = uni.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
		_ = wtWriteAll(uni, pkt)
		_ = uni.Close()
	}
}

func (s *WebTransportV8Session) audioSendLoop() {
	for pkt := range s.audioCh {
		if s.closedAt.Load() {
			return
		}
		if len(pkt) <= UDPFECMaxPacketBytes {
			if err := s.sendDatagram(pkt); err == nil {
				s.audioFramesSent.Add(1)
			}
			continue
		}
		// Uncompressed 20 ms 48 kHz stereo PCM16 (3860 B) exceeds single QUIC datagram MTU;
		// send each frame on its own lightweight unidirectional QUIC stream for 0-HoL delivery.
		uni, err := s.wtSess.OpenUniStream()
		if err != nil {
			continue
		}
		_ = uni.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		if err := wtWriteAll(uni, pkt); err == nil {
			s.audioFramesSent.Add(1)
		}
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
		if len(trimmed) > 0 && trimmed[0] == '{' {
			s.controlMsgsIn.Add(1)
			s.server.handleControlMessage(s, trimmed)
		}
	}
}

// WebTransportV8Config configures WebTransportV8Server via decoupled interfaces and callbacks
// so main.go can wire WebTransport + audio + resize + clipboard in ~15 lines.
type WebTransportV8Config struct {
	ListenAddr           string
	PublicHost           string
	PacketConn           net.PacketConn
	STUNServers          []string
	DisableSTUN          bool
	NATKeepaliveInterval time.Duration
	CertValidity         time.Duration
	ExtraCertHosts  []string
	PacerConfig     PacerConfig
	InitialLossRate float64
	AdaptiveFEC     *bool
	Auth            *TokenAuth
	CheckOrigin     func(*http.Request) bool

	Host           V8TransportHost
	Injector       V8InputSink
	Watcher        V8TextSource
	SemanticBridge V8SemanticTarget
	Audio          *DesktopAudioBroadcaster

	BuildHello     func(clientID uint64) any
	OnAck          func(clientID uint64, epoch, fid uint32)
	OnKeyframe     func(clientID uint64)
	OnInput        func(clientID uint64, ev InputEvent)
	OnCursor       func(clientID uint64, raw []byte)
	OnClipboard    func(clientID uint64, text string, raw []byte)
	OnResize             func(clientID uint64, width, height int, dpr float64)
	OnControlEvent       func(clientID uint64, raw []byte)
	OnSessionCountChange func(count int)
}

// WebTransportV8Server serves real HTTP/3 WebTransport (`/wt`) over direct QUIC UDP using an
// auto-generated ephemeral ECDSA P-256 certificate (<= 14-day validity) and `/wt-cert-hash`.
type WebTransportV8Server struct {
	cfg            WebTransportV8Config
	host           V8TransportHost
	injector       V8InputSink
	watcher        V8TextSource
	semanticBridge V8SemanticTarget
	adaptiveFEC    bool
	auth           *TokenAuth

	tlsCert        tls.Certificate
	certHash       [32]byte
	certHashBase64 string
	certLeaf       *x509.Certificate

	wtServer *webtransport.Server

	mu           sync.Mutex
	udpConn      net.PacketConn
	stunConn     *StunDemuxConn
	natInfo      NATDiscoveryResult
	natReadyCh   chan struct{}
	natReadyOnce sync.Once
	earlyLn      *quic.EarlyListener
	serveCancel  context.CancelFunc
	serveWG      sync.WaitGroup
	port         int
	serveDone    chan struct{}
	started      bool
	sessions     map[uint64]*WebTransportV8Session
	audio        *DesktopAudioBroadcaster
	nextLocalID  atomic.Uint64
	closeOnce    sync.Once

	framesSent         atomic.Uint64
	datagramsSent      atomic.Uint64
	closedDataShards   atomic.Uint64
	closedParityShards atomic.Uint64
}

// NewWebTransportV8Server initializes an HTTP/3 WebTransport server for Pulse v8 with an
// ephemeral ECDSA P-256 certificate valid for <= 14 days (W3C serverCertificateHashes).
func NewWebTransportV8Server(cfg WebTransportV8Config) (*WebTransportV8Server, error) {
	if strings.TrimSpace(cfg.ListenAddr) == "" {
		cfg.ListenAddr = WebTransportDefaultListenAddr
	}
	if cfg.CheckOrigin == nil {
		cfg.CheckOrigin = func(_ *http.Request) bool { return true }
	}
	adaptiveFEC := cfg.AdaptiveFEC == nil || *cfg.AdaptiveFEC
	if !adaptiveFEC && cfg.InitialLossRate <= 0 {
		cfg.InitialLossRate = UDPFECDefaultLossRate
	}

	var host V8TransportHost
	if !isNilInterface(cfg.Host) {
		host = cfg.Host
	}
	var injector V8InputSink
	if !isNilInterface(cfg.Injector) {
		injector = cfg.Injector
	}
	var watcher V8TextSource
	if !isNilInterface(cfg.Watcher) {
		watcher = cfg.Watcher
	}
	var semantic V8SemanticTarget
	if !isNilInterface(cfg.SemanticBridge) {
		semantic = cfg.SemanticBridge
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
		host:           host,
		injector:       injector,
		watcher:        watcher,
		semanticBridge: semantic,
		adaptiveFEC:    adaptiveFEC,
		auth:           cfg.Auth,
		tlsCert:        tlsCert,
		certHash:       certHash,
		certHashBase64: base64.StdEncoding.EncodeToString(certHash[:]),
		certLeaf:       certLeaf,
		natInfo:        NATDiscoveryResult{NATType: NATTypeLocalOnly},
		natReadyCh:     make(chan struct{}),
		sessions:       make(map[uint64]*WebTransportV8Session),
		audio:          cfg.Audio,
	}

	h3Mux := http.NewServeMux()
	h3Mux.HandleFunc("/wt", s.handleWTUpgrade)
	h3Mux.HandleFunc("/wt-cert-hash", s.HandleCertHash)
	h3Mux.HandleFunc("/wt-info", s.HandleCertHash)
	h3Mux.HandleFunc("/wt-punch", s.HandlePunch)

	var h3Handler http.Handler = h3Mux
	if s.auth != nil && s.auth.Enabled() {
		h3Handler = s.auth.Wrap(h3Mux)
	}

	h3Server := &http3.Server{
		Addr:    cfg.ListenAddr,
		Handler: h3Handler,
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

// HandleCertHash serves `/wt-cert-hash` and `/wt-info`, advertising the certificate hash,
// endpoint URL, discovered NAT reflexive address/type, and hole-punching endpoint.
func (s *WebTransportV8Server) HandleCertHash(w http.ResponseWriter, r *http.Request) {
	if r != nil && r.Method == http.MethodPost {
		s.HandlePunch(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	w.Header().Set("Cache-Control", "no-store")
	if r != nil && r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	host := s.cfg.PublicHost
	if host == "" && r != nil {
		host = r.Host
	}
	wtURL := s.URL(host)
	if s.auth != nil && s.auth.Enabled() {
		wtURL = s.auth.AppendTokenQuery(wtURL)
	}
	nat := s.NATInfo()
	natType := nat.NATType
	if natType == "" {
		natType = NATTypeLocalOnly
	}
	resp := WebTransportCertHashResponse{
		Hash:          s.certHashBase64,
		Port:          s.Port(),
		URL:           wtURL,
		Algorithm:     "sha-256",
		ExpiresAt:     s.certLeaf.NotAfter.UTC().Format(time.RFC3339),
		PublicAddr:    nat.PublicAddr,
		NATType:       natType,
		STUNRTTMs:     nat.STUNRTTMs,
		PunchEndpoint: "/wt-punch",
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
			w.Header().Set("WWW-Authenticate", `Bearer realm="pulse"`)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}` + "\n"))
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

// SetAudioBroadcaster attaches or replaces the DesktopAudioBroadcaster for WebTransport sessions.
func (s *WebTransportV8Server) SetAudioBroadcaster(ab *DesktopAudioBroadcaster) {
	s.mu.Lock()
	old := s.audio
	s.audio = ab
	sessions := make([]*WebTransportV8Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		sessions = append(sessions, sess)
	}
	s.mu.Unlock()

	for _, sess := range sessions {
		if old != nil {
			old.Unsubscribe(sess.id)
		}
		if ab != nil {
			ab.Subscribe(sess.id, sess)
		}
	}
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
				log.Printf("v8-wt: STUN NAT discovery public=%s nat=%s rtt=%.2fms", res.PublicAddr, res.NATType, res.STUNRTTMs)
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
					log.Printf("v8-wt: serve loop ended: %v", acceptErr)
				}
				return
			}
			s.serveWG.Add(1)
			go func(qc *quic.Conn) {
				defer s.serveWG.Done()
				if err := s.wtServer.ServeQUICConn(qc); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
					log.Printf("v8-wt: quic conn ended: %v", err)
				}
			}(qconn)
		}
	}()
	return nil
}

// ListenAndServe binds the configured UDP address and blocks serving HTTP/3 WebTransport.
func (s *WebTransportV8Server) ListenAndServe() error {
	if err := s.Start(); err != nil {
		return err
	}
	s.mu.Lock()
	done := s.serveDone
	s.mu.Unlock()
	if done != nil {
		<-done
	}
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

// BroadcastText fans out one NDJSON control message (e.g. `cur`, `clip`, `resize`) to every session.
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

// BroadcastClipboard pushes a `clip` NDJSON update to every connected WebTransport session.
func (s *WebTransportV8Server) BroadcastClipboard(text string) {
	raw, err := json.Marshal(WebTransportClipboardMessage{
		Type: "clip",
		Text: text,
	})
	if err == nil {
		s.BroadcastText(string(raw))
	}
}

// BroadcastCursor fans out one 0x09 binary cursor shape packet to every connected session.
func (s *WebTransportV8Server) BroadcastCursor(packet []byte) {
	if len(packet) == 0 {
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
		sess.SendCursor(packet)
	}
}

// FECSummary aggregates live adaptive Cauchy FEC state across all active and historical sessions.
func (s *WebTransportV8Server) FECSummary() V8FECSummary {
	if s == nil {
		return V8FECSummary{Adaptive: true, Regime: FECRegimeClean.String()}
	}
	if !s.adaptiveFEC {
		return V8FECSummary{Adaptive: false, Regime: "fixed"}
	}
	s.mu.Lock()
	list := make([]*WebTransportV8Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		list = append(list, sess)
	}
	s.mu.Unlock()

	regime := FECRegimeClean
	totalData := s.closedDataShards.Load()
	totalParity := s.closedParityShards.Load()
	for _, sess := range list {
		st := sess.FECStats()
		if st.Regime > regime {
			regime = st.Regime
		}
		totalData += st.TotalDataShards
		totalParity += st.TotalParityShards
	}
	var overheadPct float64
	if totalData > 0 {
		overheadPct = float64(totalParity) * 100.0 / float64(totalData)
	}
	return V8FECSummary{
		Adaptive:     true,
		Regime:       regime.String(),
		OverheadPct:  overheadPct,
		ParityShards: totalParity,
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
		Type:       "hello",
		Codec:      CodecHigh444,
		Profile:    ProfileHigh444,
		Chroma:     Chroma444,
		W:          1920,
		H:          1080,
		FPS:        s.cfg.PacerConfig.FPS,
		AllowInput: true,
	}
	if s.host != nil {
		base = s.host.BuildHello()
		if base.Type == "" {
			base.Type = "hello"
		}
		if base.Chroma == "" {
			base.Chroma = Chroma444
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
		Audio:      base.Audio,
		AllowInput: base.AllowInput,
		Transport:  "webtransport-h3-quic",
		ClientID:   clientID,
		Features:   []string{"webtransport_h3", "cauchy_fec_0x53", "bbr_pacer", "audio_0x04", "v8_h264_444"},
	}
	raw, _ := json.Marshal(msg)
	return string(raw)
}

func (s *WebTransportV8Server) registerSession(sess *WebTransportV8Session) {
	if s.host != nil {
		s.host.AddClient(sess)
	}
	if s.watcher != nil {
		s.watcher.SubscribeText(sess)
	}
	if s.semanticBridge != nil {
		s.semanticBridge.Subscribe(sess)
	}
	s.mu.Lock()
	audio := s.audio
	s.mu.Unlock()
	if audio != nil {
		audio.Subscribe(sess.id, sess)
	}
}

func (s *WebTransportV8Server) unregisterSession(sess *WebTransportV8Session) {
	s.mu.Lock()
	audio := s.audio
	s.mu.Unlock()
	if audio != nil {
		audio.Unsubscribe(sess.id)
	}
	if s.semanticBridge != nil {
		s.semanticBridge.Unsubscribe(sess)
	}
	if s.watcher != nil {
		s.watcher.UnsubscribeText(sess)
	}
	if s.host != nil {
		s.host.RemoveClient(sess)
	}
}

func (s *WebTransportV8Server) dispatchInputEvent(clientID uint64, ev InputEvent) {
	if s.cfg.OnInput != nil {
		s.cfg.OnInput(clientID, ev)
	}
	switch ev.Type {
	case "m":
		if s.injector != nil {
			s.injector.Move(ev.X, ev.Y)
		}
		if s.semanticBridge != nil {
			s.semanticBridge.UpdatePointerNorm(ev.X, ev.Y)
		}
	case "b":
		if s.injector != nil {
			s.injector.Button(ev.Button, ev.Down, ev.X, ev.Y)
		}
		if s.semanticBridge != nil {
			s.semanticBridge.NotifyInputActivity()
		}
	case "w":
		if s.injector != nil {
			s.injector.Wheel(int(math.Round(ev.DX)), int(math.Round(ev.DY)))
		}
	case "wp":
		if s.injector != nil {
			s.injector.WheelPixels(ev.X > 0 || ev.Y > 0, ev.X, ev.Y, ev.DX, ev.DY)
		}
		if s.semanticBridge != nil {
			s.semanticBridge.NotifyInputActivity()
		}
		if seq := ev.EffectiveScrollSeq(); seq > 0 && s.host != nil {
			if sh, ok := s.host.(V8ScrollAckHost); ok {
				sh.RecordPendingScroll(clientID, seq, ev.DX, ev.DY)
			}
		}
	case "k":
		if s.injector != nil {
			s.injector.Key(ev.Keysym, ev.Down)
		}
		if s.semanticBridge != nil {
			s.semanticBridge.NotifyInputActivity()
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
		sess.OnAck(fid)
		if s.host != nil {
			s.host.OnClientFrameAck(sess.id, epoch, fid)
		}
		if s.cfg.OnAck != nil {
			s.cfg.OnAck(sess.id, epoch, fid)
		}

	case "nack":
		var msg wtNackMessage
		if json.Unmarshal(raw, &msg) != nil {
			return
		}
		fid := msg.Fid
		if fid == 0 {
			fid = msg.FrameID
		}
		ackedFid := msg.AckedFid
		if ackedFid == 0 {
			ackedFid = fid
		}
		sess.OnNack(fid, msg.ShardsSent, msg.ShardsLost, msg.MaxBurst, msg.RTTMs)
		if s.host != nil {
			if rh, ok := s.host.(V8RecoveryHost); ok {
				rh.RequestRecovery(sess.id, ackedFid)
			} else {
				s.host.RequestKeyframe()
			}
		}
		if s.cfg.OnKeyframe != nil {
			s.cfg.OnKeyframe(sess.id)
		}

	case "ping":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) == nil {
			if encoded, err := json.Marshal(wsPongMessage{Type: "pong", Ts: ev.TS, ScrollAck: true}); err == nil {
				sess.SendText(string(encoded))
			}
		}

	case "kf":
		var msg wtKFMessage
		_ = json.Unmarshal(raw, &msg)
		ackedFid := msg.AckedFid
		if ackedFid == 0 {
			ackedFid = msg.Fid
		}
		if ackedFid == 0 {
			ackedFid = msg.FrameID
		}
		if s.host != nil {
			if rh, ok := s.host.(V8RecoveryHost); ok && !msg.Force && ackedFid > 0 && rh.IntraRefresh() {
				rh.RequestRecovery(sess.id, ackedFid)
			} else {
				s.host.RequestKeyframe()
			}
		}
		if s.cfg.OnKeyframe != nil {
			s.cfg.OnKeyframe(sess.id)
		}

	case "caps", "client_hello":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) == nil && s.host != nil {
			if supports444, ok := ev.Negotiates444(); ok {
				if ch, ok := s.host.(V8CapsHost); ok {
					ch.SetClientCaps(sess.id, supports444)
				}
			}
		}

	case "pause":
		if s.host != nil {
			if ph, ok := s.host.(V8PauseHost); ok {
				ph.SetClientPaused(sess.id, true)
			}
		}

	case "resume":
		if s.host != nil {
			if ph, ok := s.host.(V8PauseHost); ok {
				ph.SetClientPaused(sess.id, false)
			}
		}

	case "cur", "cursor":
		if s.cfg.OnCursor != nil {
			s.cfg.OnCursor(sess.id, raw)
		}

	case "clip":
		var msg WebTransportClipboardMessage
		if json.Unmarshal(raw, &msg) != nil {
			return
		}
		if s.cfg.OnClipboard != nil {
			s.cfg.OnClipboard(sess.id, msg.Text, raw)
		}

	case "resize":
		var msg WebTransportResizeMessage
		if json.Unmarshal(raw, &msg) != nil {
			return
		}
		w := msg.W
		if w <= 0 {
			w = msg.Width
		}
		h := msg.H
		if h <= 0 {
			h = msg.Height
		}
		if w > 0 && h > 0 && s.cfg.OnResize != nil {
			s.cfg.OnResize(sess.id, w, h, msg.DPR)
		}

	case "fec_feedback", "fec_ack":
		var msg wtFECFeedbackMessage
		if json.Unmarshal(raw, &msg) != nil {
			return
		}
		sess.OnFECFeedback(msg)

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
				s.dispatchInputEvent(sess.id, ev)
			}
		}

	case "m", "b", "w", "wp", "k", "paste", "release":
		var ev InputEvent
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		s.dispatchInputEvent(sess.id, ev)
	}
}

func (s *WebTransportV8Server) handleWTUpgrade(w http.ResponseWriter, r *http.Request) {
	wtSess, err := s.wtServer.Upgrade(w, r)
	if err != nil {
		log.Printf("v8-wt: upgrade error from %s: %v", r.RemoteAddr, err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	cid := s.nextClientID()
	sess := newWebTransportV8Session(cid, wtSess, s, s.cfg.PacerConfig, s.cfg.InitialLossRate, s.adaptiveFEC)

	openCtx, openCancel := context.WithTimeout(sess.ctx, 5*time.Second)
	ctrlStr, err := wtSess.OpenStreamSync(openCtx)
	openCancel()
	if err != nil {
		log.Printf("v8-wt: open control stream error client=%d: %v", cid, err)
		sess.Close()
		return
	}
	sess.mu.Lock()
	sess.ctrlStr = ctrlStr
	sess.mu.Unlock()

	s.mu.Lock()
	s.sessions[cid] = sess
	sessCount := len(s.sessions)
	s.mu.Unlock()
	if s.cfg.OnSessionCountChange != nil {
		s.cfg.OnSessionCountChange(sessCount)
	}

	sess.SendText(s.buildHelloJSON(cid))
	s.registerSession(sess)

	log.Printf("v8-wt: HTTP/3 WebTransport session open client=%d remote=%s mtu<=%dB adaptive_fec=%v", cid, wtSess.RemoteAddr(), UDPFECMaxPacketBytes, s.adaptiveFEC)

	var wg sync.WaitGroup
	wg.Add(7)

	go func() {
		defer wg.Done()
		sess.videoSendLoop()
	}()
	go func() {
		defer wg.Done()
		sess.audioSendLoop()
	}()
	go func() {
		defer wg.Done()
		sess.cursorSendLoop()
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
				sess.controlReaderLoop(str)
			}(cStr)
		}
	}()

	<-sess.ctx.Done()

	s.mu.Lock()
	if cur, ok := s.sessions[cid]; ok && cur == sess {
		delete(s.sessions, cid)
	}
	sessCountAfter := len(s.sessions)
	s.mu.Unlock()
	if s.cfg.OnSessionCountChange != nil {
		s.cfg.OnSessionCountChange(sessCountAfter)
	}

	s.unregisterSession(sess)
	sess.Close()
	wg.Wait()

	if s.injector != nil {
		s.injector.ReleaseAll()
	}
	log.Printf("v8-wt: HTTP/3 WebTransport session closed client=%d", cid)
}
