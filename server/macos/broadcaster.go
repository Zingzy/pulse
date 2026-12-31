package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	inputWakePaintLead  = 2500 * time.Microsecond
	inputWakeMinSpacing = 8 * time.Millisecond
)

func computeInputWakeTarget(now, lastCaptureAt, nextTick time.Time, frameInterval time.Duration) time.Time {
	paintLead := inputWakePaintLead
	if frameInterval > 0 && frameInterval/3 < paintLead {
		paintLead = frameInterval / 3
	}
	minSpacing := inputWakeMinSpacing
	if frameInterval > 0 && frameInterval/2 < minSpacing {
		minSpacing = frameInterval / 2
	}
	target := now.Add(paintLead)
	if !lastCaptureAt.IsZero() {
		if minAllowed := lastCaptureAt.Add(minSpacing); minAllowed.After(target) {
			target = minAllowed
		}
	}
	if target.After(nextTick) {
		target = nextTick
	}
	return target
}

type V8FrameSink interface {
	ClientID() uint64
	SendFrame(packet []byte, epoch uint32, isKey bool) bool
	SendText(text string)
}

type V8BinarySink interface {
	SendBinary(data []byte)
}

type V8PausableSink interface {
	SetPaused(paused bool)
}

type BroadcasterConfig struct {
	Width                    int
	Height                   int
	FPS                      int
	Codec                    FrameCodec
	Chroma                   ChromaMode
	BitrateKbps              int
	MaxBitrateKbps           int
	BaseCRF                  float32
	Demo                     bool
	AllowInput               bool
	AdaptiveScale            bool
	AdaptiveScaleThresholdMs float64
	AdaptiveScaleSettle      time.Duration
	Audio                    bool
	DemoAudio                bool
	AudioOpus                bool
	HideRemoteCursor         bool
	CursorPollInterval       time.Duration
	ClipboardPollInterval    time.Duration

	// Optional dependency injection for tests or custom backends.
	EncoderFactory     func(cfg EncoderConfig) (FrameEncoder, error)
	CapturerFactory    func(w, h, fps int, chroma ChromaMode, demo bool) (FrameCapturer, error)
	ScalerFactory      func(dstW, dstH int, chroma ChromaMode) (GPUFrameScaler, error)
	AudioSourceFactory func(demo bool, capSrc FrameCapturer) (AudioSource, error)
	CursorProvider     CursorProvider
	ClipboardProvider  ClipboardProvider
}

type V8Stats struct {
	Engine        string              `json:"engine"`
	Backend       string              `json:"backend"`
	Capture       string              `json:"capture"`
	UsingHW       bool                `json:"using_hw"`
	Codec         string              `json:"codec"`
	Profile       string              `json:"profile"`
	Chroma        string              `json:"chroma"`
	AllowInput    bool                `json:"allow_input"`
	Width         int                 `json:"width"`
	Height        int                 `json:"height"`
	TargetFPS     int                 `json:"target_fps"`
	FPS           float64             `json:"fps"`
	LiveFPS       float64             `json:"live_fps"`
	Mbps          float64             `json:"mbps"`
	LiveMbps      float64             `json:"live_mbps"`
	GrabMs        float64             `json:"grab_ms"`
	ConvertMs     float64             `json:"convert_ms"`
	EncMs         float64             `json:"enc_ms"`
	AvgGrabMs     float64             `json:"avg_grab_ms"`
	AvgConvertMs  float64             `json:"avg_convert_ms"`
	AvgEncodeMs   float64             `json:"avg_encode_ms"`
	CPUPct        float64             `json:"cpu_pct"`
	Idle          bool                `json:"idle"`
	Encoded       uint64              `json:"encoded"`
	BytesTotal    uint64              `json:"bytes_total"`
	Keyframes     uint64              `json:"keyframes"`
	Paintovers    uint64              `json:"paintovers"`
	AvgKB         float64             `json:"avg_kb"`
	MaxKB         float64             `json:"max_kb"`
	Epoch         uint32              `json:"epoch"`
	CRF           float32             `json:"crf"`
	BaseCRF       float32             `json:"base_crf"`
	BitrateKbps   int                 `json:"bitrate_kbps"`
	MaxKbps       int                 `json:"max_kbps"`
	AvgDirtyPct   float64             `json:"avg_dirty_pct"`
	AvgDirtyRects float64             `json:"avg_dirty_rects"`
	WSViewers     int                 `json:"ws_viewers"`
	Flow          FlowStats           `json:"flow"`
	WebTransport  *WebTransportStats  `json:"webtransport,omitempty"`
	AdaptiveScale      *AdaptiveScaleStats `json:"adaptive_scale,omitempty"`
	MetalNative444fCSC bool                `json:"metalNative444fCSC"`
	AudioEnabled       bool                `json:"audio_enabled"`
	AudioBackend       string              `json:"audio_backend,omitempty"`
	AudioCodec         string              `json:"audio_codec,omitempty"`
	AudioFrames        uint64              `json:"audio_frames"`
	AudioBytes         uint64              `json:"audio_bytes"`
	CursorHash         uint32              `json:"cursorHash"`
	HideRemoteCursor   bool                `json:"hide_remote_cursor,omitempty"`
}

type v8FrameSample struct {
	ts         time.Time
	bytes      uint64
	grabUs     uint64
	convertUs  uint64
	encUs      uint64
	dirtyPct   float64
	dirtyRects int
	hasDirty   bool
}

type V8Broadcaster struct {
	cfg       BroadcasterConfig
	startedAt time.Time

	mu             sync.Mutex
	width          int
	height         int
	codec          FrameCodec
	chroma         ChromaMode
	codecStr       string
	profileStr     string
	encoderBackend string
	captureBackend string
	usingHW        bool
	clients        map[uint64]V8FrameSink
	wtServer       *WebTransportV8Server
	scaleCtl       *AdaptiveScaleController
	activeCapturer FrameCapturer
	audioBackend   string
	audioCodec     string
	audioCancel    context.CancelFunc
	lastCursorPkt  []byte
	lastResizeLog  time.Time

	cursorPlane *CursorPlane
	clipSync    *ClipboardSync

	wakeCh       chan struct{}
	audioWakeCh  chan struct{}
	cursorWakeCh chan struct{}
	clipWakeCh   chan struct{}
	stopCh       chan struct{}
	doneCh       chan struct{}
	audioDoneCh  chan struct{}
	cursorDoneCh chan struct{}
	clipDoneCh   chan struct{}

	stopOnce sync.Once

	nextClientID atomic.Uint64
	flowCtl      *FlowController
	waitTracker  *ScreenWaitTracker

	forceIDR           atomic.Bool
	reconfigure        atomic.Bool
	helloDirty         atomic.Bool
	inputWoke          atomic.Bool
	idle               atomic.Bool
	metalNative444fCSC atomic.Bool
	epoch              atomic.Uint32
	lastCRFB           atomic.Uint32
	curBitrateKbps     atomic.Int32
	cursorHash         atomic.Uint32

	encodedCount   atomic.Uint64
	keyframeCount  atomic.Uint64
	paintoverCount atomic.Uint64
	bytesTotal     atomic.Uint64
	maxFrameBytes  atomic.Uint64
	grabUsTotal    atomic.Uint64
	convertUsTotal atomic.Uint64
	encodeUsTotal  atomic.Uint64

	audioSeq    atomic.Uint32
	audioFrames atomic.Uint64
	audioBytes  atomic.Uint64

	winMu         sync.Mutex
	winSamples    []v8FrameSample
	recentSamples []v8FrameSample
	cpu           cpuSampler
}

func NewV8Broadcaster(cfg BroadcasterConfig) *V8Broadcaster {
	if cfg.Width <= 0 {
		cfg.Width = 1920
	}
	if cfg.Height <= 0 {
		cfg.Height = 1080
	}
	if cfg.FPS <= 0 {
		cfg.FPS = 60
	}
	if cfg.Codec == "" {
		cfg.Codec = CodecTypeH264
	}
	if cfg.Chroma == "" {
		cfg.Chroma = Chroma420
	}
	if cfg.BitrateKbps <= 0 {
		cfg.BitrateKbps = DefaultBitrateKbps
	}
	if cfg.MaxBitrateKbps <= 0 {
		cfg.MaxBitrateKbps = DefaultMaxKbps
	}
	if cfg.BaseCRF <= 0 {
		cfg.BaseCRF = DefaultBaseCRF
	}
	if cfg.EncoderFactory == nil {
		cfg.EncoderFactory = NewPlatformEncoder
	}
	if cfg.CapturerFactory == nil {
		wantSCKAudio := cfg.Audio && !cfg.Demo && !cfg.DemoAudio
		hideRemoteCursor := cfg.HideRemoteCursor
		cfg.CapturerFactory = func(w, h, fps int, chroma ChromaMode, demo bool) (FrameCapturer, error) {
			return NewPlatformCapturerWithOptions(w, h, fps, chroma, demo, wantSCKAudio, hideRemoteCursor)
		}
	}
	if cfg.ScalerFactory == nil {
		cfg.ScalerFactory = NewPlatformFrameScaler
	}
	if cfg.AudioSourceFactory == nil {
		cfg.AudioSourceFactory = func(demo bool, capSrc FrameCapturer) (AudioSource, error) {
			if demo {
				return NewDemoAudioSource(), nil
			}
			return NewPlatformAudioSource(capSrc)
		}
	}
	if cfg.CursorPollInterval <= 0 {
		cfg.CursorPollInterval = DefaultCursorPollInterval
	}
	if cfg.ClipboardPollInterval <= 0 {
		cfg.ClipboardPollInterval = DefaultClipboardPollInterval
	}
	if cfg.CursorProvider == nil {
		cfg.CursorProvider = NewPlatformCursorProvider(cfg.Demo)
	}
	if cfg.ClipboardProvider == nil {
		cfg.ClipboardProvider = NewPlatformClipboard(cfg.Demo)
	}

	codecStr, profileStr := CodecInfoForStream(cfg.Codec, cfg.Chroma, cfg.Width, cfg.Height, cfg.FPS)

	var scaleCtl *AdaptiveScaleController
	if cfg.AdaptiveScale {
		scaleCtl = NewAdaptiveScaleController(AdaptiveScaleConfig{
			Enabled:        true,
			NativeWidth:    cfg.Width,
			NativeHeight:   cfg.Height,
			HighEncodeMs:   cfg.AdaptiveScaleThresholdMs,
			SettleDuration: cfg.AdaptiveScaleSettle,
		})
	}

	clipSync := NewClipboardSync(cfg.ClipboardProvider)
	clipSync.Seed()

	b := &V8Broadcaster{
		cfg:            cfg,
		startedAt:      time.Now(),
		width:          cfg.Width,
		height:         cfg.Height,
		codec:          cfg.Codec,
		chroma:         cfg.Chroma,
		codecStr:       codecStr,
		profileStr:     profileStr,
		encoderBackend: "videotoolbox-hw",
		captureBackend: "screencapturekit-zerocopy",
		clients:        make(map[uint64]V8FrameSink),
		scaleCtl:       scaleCtl,
		cursorPlane:    NewCursorPlaneWithProvider(cfg.CursorProvider),
		clipSync:       clipSync,
		wakeCh:         make(chan struct{}, 1),
		audioWakeCh:    make(chan struct{}, 1),
		cursorWakeCh:   make(chan struct{}, 1),
		clipWakeCh:     make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
		doneCh:         make(chan struct{}),
		audioDoneCh:    make(chan struct{}),
		cursorDoneCh:   make(chan struct{}),
		clipDoneCh:     make(chan struct{}),
		flowCtl:        NewFlowController(),
		waitTracker:    NewScreenWaitTracker(),
	}
	if cfg.Demo {
		b.captureBackend = "demo-cvpixelbuffer-iosurface"
	}
	b.idle.Store(true)
	b.lastCRFB.Store(math.Float32bits(cfg.BaseCRF))
	b.curBitrateKbps.Store(int32(cfg.BitrateKbps))
	go b.loop()
	if cfg.Audio || cfg.DemoAudio {
		go b.audioLoop()
	} else {
		close(b.audioDoneCh)
	}
	go b.cursorLoop()
	go b.clipboardLoop()
	return b
}

func (b *V8Broadcaster) Close() {
	b.stopOnce.Do(func() {
		close(b.stopCh)
		b.cancelActiveAudio()
		b.wake()
		b.wakeAudio()
		b.wakeCursor()
		b.wakeClipboard()
	})
	<-b.doneCh
	<-b.audioDoneCh
	<-b.cursorDoneCh
	<-b.clipDoneCh
	if b.cursorPlane != nil {
		_ = b.cursorPlane.Close()
	}
}

func (b *V8Broadcaster) NextClientID() uint64 {
	return b.nextClientID.Add(1)
}

func (b *V8Broadcaster) MonotonicPtsUs() uint64 {
	d := time.Since(b.startedAt)
	if d < 0 {
		return 0
	}
	return uint64(d.Microseconds())
}

func (b *V8Broadcaster) Dimensions() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.width, b.height
}

func (b *V8Broadcaster) activeCodecChroma() (FrameCodec, ChromaMode) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.codec, b.chroma
}

func (b *V8Broadcaster) BuildHello() HelloMessage {
	b.mu.Lock()
	w, h := b.width, b.height
	codec, profile := b.codecStr, b.profileStr
	chroma := b.chroma
	b.mu.Unlock()
	if chroma == "" {
		chroma = Chroma420
	}
	return HelloMessage{
		Type:       "hello",
		Codec:      codec,
		Profile:    profile,
		Chroma:     string(chroma),
		W:          w,
		H:          h,
		FPS:        b.cfg.FPS,
		AllowInput: b.cfg.AllowInput,
		Audio:      b.cfg.Audio || b.cfg.DemoAudio,
	}
}

func (b *V8Broadcaster) wake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *V8Broadcaster) wakeAudio() {
	select {
	case b.audioWakeCh <- struct{}{}:
	default:
	}
}

func (b *V8Broadcaster) wakeCursor() {
	select {
	case b.cursorWakeCh <- struct{}{}:
	default:
	}
}

func (b *V8Broadcaster) wakeClipboard() {
	select {
	case b.clipWakeCh <- struct{}{}:
	default:
	}
}

func (b *V8Broadcaster) cancelActiveAudio() {
	b.mu.Lock()
	cancel := b.audioCancel
	b.audioCancel = nil
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (b *V8Broadcaster) RequestKeyframe() {
	b.forceIDR.Store(true)
	b.wake()
}

func (b *V8Broadcaster) NotifyActivity() {
	b.inputWoke.Store(true)
	b.wake()
}

func (b *V8Broadcaster) AddClient(s V8FrameSink) {
	id := s.ClientID()
	b.mu.Lock()
	b.clients[id] = s
	cachedCursor := b.lastCursorPkt
	b.mu.Unlock()
	if len(cachedCursor) > 0 {
		if bs, ok := s.(V8BinarySink); ok {
			bs.SendBinary(cachedCursor)
		}
	}
	b.RequestKeyframe()
	b.wakeAudio()
	b.wakeCursor()
	b.wakeClipboard()
}

func (b *V8Broadcaster) RemoveClient(s V8FrameSink) {
	id := s.ClientID()
	if b.flowCtl != nil {
		b.flowCtl.RemoveClient(id)
	}
	b.mu.Lock()
	delete(b.clients, id)
	remaining := len(b.clients)
	b.mu.Unlock()
	b.wake()
	if remaining == 0 {
		b.cancelActiveAudio()
		b.wakeAudio()
		b.wakeCursor()
		b.wakeClipboard()
	}
}

func (b *V8Broadcaster) OnClientFrameAck(clientID uint64, epoch, fid uint32) {
	if b.flowCtl != nil {
		b.flowCtl.OnFrameAck(clientID, epoch, fid, time.Now())
	}
	b.wake()
}

func (b *V8Broadcaster) WaitTracker() *ScreenWaitTracker {
	return b.waitTracker
}

func (b *V8Broadcaster) FlowController() *FlowController {
	return b.flowCtl
}

func (b *V8Broadcaster) SetWebTransportServer(wt *WebTransportV8Server) {
	b.mu.Lock()
	b.wtServer = wt
	b.mu.Unlock()
}

// PauseClient detaches a paused viewer from global flow control so hidden tabs never
// stall active viewers.
func (b *V8Broadcaster) PauseClient(clientID uint64) {
	if b.flowCtl != nil {
		b.flowCtl.RemoveClient(clientID)
	}
	b.wake()
}

// ResumeClient triggers an immediate IDR keyframe for a returning viewer.
func (b *V8Broadcaster) ResumeClient(_ uint64) {
	b.RequestKeyframe()
}

// HandleClientResize accepts { t: "resize", w, h } gracefully as a safe no-op on macOS
// (bounded log so rapid iframe resize observers never flood logs).
func (b *V8Broadcaster) HandleClientResize(clientID uint64, w, h int) {
	now := time.Now()
	b.mu.Lock()
	shouldLog := now.Sub(b.lastResizeLog) >= 5*time.Second
	if shouldLog {
		b.lastResizeLog = now
	}
	curW, curH := b.width, b.height
	b.mu.Unlock()
	if shouldLog && w > 0 && h > 0 {
		log.Printf("pulse-v8-gpu: client %d requested resize %dx%d (macOS host fixed at %dx%d; no-op)", clientID, w, h, curW, curH)
	}
}

// HandleClientCaps negotiates codec fallback when a viewer reports lack of 4:4:4 decoder support
// (e.g. Safari/Firefox sending { t: "caps", hevc_444: false } while streaming HEVC 4:4:4).
func (b *V8Broadcaster) HandleClientCaps(clientID uint64, h264444, hevc444 *bool) {
	b.mu.Lock()
	needFallback := false
	reason := ""
	if b.codec == CodecTypeHEVC && b.chroma == Chroma444 && hevc444 != nil && !*hevc444 {
		needFallback = true
		reason = "hevc_444=false"
	} else if b.codec == CodecTypeH264 && b.chroma == Chroma444 && h264444 != nil && !*h264444 {
		needFallback = true
		reason = "h264_444=false"
	}
	if needFallback {
		b.codec = CodecTypeH264
		b.chroma = Chroma420
		b.codecStr, b.profileStr = CodecInfoForStream(CodecTypeH264, Chroma420, b.width, b.height, b.cfg.FPS)
	}
	b.mu.Unlock()

	if needFallback {
		log.Printf("pulse-v8-gpu: client %d reported %s; switching pipeline to H.264 4:2:0 fallback", clientID, reason)
		b.helloDirty.Store(true)
		b.reconfigure.Store(true)
		b.forceIDR.Store(true)
		b.wake()
	}
}

// EchoScrollAck replies to a client wheel event carrying a scrollSeq with viewport rect
// [0, 0, w, h] and moved=true on non-zero scroll so opt-in Scroll Timewarp reconciles cleanly.
func (b *V8Broadcaster) EchoScrollAck(sink V8FrameSink, ev InputEvent) {
	if sink == nil {
		return
	}
	if seq := ev.EffectiveScrollSeq(); seq > 0 {
		w, h := b.Dimensions()
		sink.SendText(BuildScrollAckWithBoundsJSON(seq, ev.DX, ev.DY, w, h))
	}
}

func (b *V8Broadcaster) viewerCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.clients)
}

func (b *V8Broadcaster) snapshotClients() []V8FrameSink {
	b.mu.Lock()
	out := make([]V8FrameSink, 0, len(b.clients))
	for _, s := range b.clients {
		out = append(out, s)
	}
	b.mu.Unlock()
	return out
}

func (b *V8Broadcaster) broadcastFrame(pkt []byte, epoch, fid uint32, isKey bool, sentAt time.Time) {
	sinks := b.snapshotClients()
	for _, s := range sinks {
		if s.SendFrame(pkt, epoch, isKey) && b.flowCtl != nil {
			b.flowCtl.OnFrameSent(s.ClientID(), epoch, fid, len(pkt), sentAt)
		}
	}
}

// BroadcastBinary fans out one non-video binary packet (such as 0x04 audio or 0x09 cursor)
// to every connected WebSocket and WebTransport viewer.
func (b *V8Broadcaster) BroadcastBinary(pkt []byte) {
	if len(pkt) == 0 {
		return
	}
	sinks := b.snapshotClients()
	for _, s := range sinks {
		if bs, ok := s.(V8BinarySink); ok {
			bs.SendBinary(pkt)
		}
	}
}

// BroadcastText fans out one JSON control text message to every connected viewer.
func (b *V8Broadcaster) BroadcastText(text string) {
	b.BroadcastTextExcept(text, 0)
}

// BroadcastTextExcept fans out one JSON control text message to all connected viewers
// except excludeClientID (0 sends to all).
func (b *V8Broadcaster) BroadcastTextExcept(text string, excludeClientID uint64) {
	if text == "" {
		return
	}
	sinks := b.snapshotClients()
	for _, s := range sinks {
		if excludeClientID != 0 && s.ClientID() == excludeClientID {
			continue
		}
		s.SendText(text)
	}
}

// CachedCursorPacket returns a defensive copy of the latest cached 0x09 cursor packet.
func (b *V8Broadcaster) CachedCursorPacket() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.lastCursorPkt) == 0 {
		return nil
	}
	cp := make([]byte, len(b.lastCursorPkt))
	copy(cp, b.lastCursorPkt)
	return cp
}

// CursorHash returns the FNV-1a 32-bit hash of the latest cached 0x09 cursor shape.
func (b *V8Broadcaster) CursorHash() uint32 {
	return b.cursorHash.Load()
}

func (b *V8Broadcaster) pollCursorOnce() {
	if b.cursorPlane == nil || !b.cursorPlane.Available() {
		return
	}
	pkt, changed, err := b.cursorPlane.Poll()
	if err != nil || !changed || len(pkt) == 0 {
		return
	}
	cp := make([]byte, len(pkt))
	copy(cp, pkt)
	hash := cursorPacketHash(cp)
	b.mu.Lock()
	b.lastCursorPkt = cp
	b.mu.Unlock()
	b.cursorHash.Store(hash)
	b.BroadcastBinary(cp)
}

func (b *V8Broadcaster) cursorLoop() {
	defer close(b.cursorDoneCh)

	interval := b.cfg.CursorPollInterval
	if interval <= 0 {
		interval = DefaultCursorPollInterval
	}

	for {
		select {
		case <-b.stopCh:
			return
		default:
		}

		if b.viewerCount() == 0 {
			select {
			case <-b.stopCh:
				return
			case <-b.cursorWakeCh:
			}
			continue
		}

		b.pollCursorOnce()
		ticker := time.NewTicker(interval)
		for {
			if b.viewerCount() == 0 {
				break
			}
			select {
			case <-b.stopCh:
				ticker.Stop()
				return
			case <-b.cursorWakeCh:
				if b.viewerCount() == 0 {
					goto idleCursor
				}
			case <-ticker.C:
				if b.viewerCount() == 0 {
					goto idleCursor
				}
				b.pollCursorOnce()
			}
		}
	idleCursor:
		ticker.Stop()
	}
}

// ClipboardText returns the current host clipboard text.
func (b *V8Broadcaster) ClipboardText() (string, error) {
	if b.clipSync == nil {
		return "", nil
	}
	return b.clipSync.Read()
}

// SetClipboard writes text to the host clipboard (for REST POST /clipboard) and
// broadcasts {t:"clip", text} to connected viewers when non-empty and changed.
func (b *V8Broadcaster) SetClipboard(text string) error {
	if b.clipSync == nil {
		return nil
	}
	changed, err := b.clipSync.Write(text)
	if err != nil {
		return err
	}
	if changed && text != "" {
		if msg, mErr := BuildClipboardJSON(truncateClipboardUTF8(text, maxClipboardBytes)); mErr == nil {
			b.BroadcastText(msg)
		}
	}
	return nil
}

// SetClipboardFromClient writes client-sent {t:"clip", text} into the host clipboard
// without echoing back to the originating client, while fanning out to any other viewers.
func (b *V8Broadcaster) SetClipboardFromClient(clientID uint64, text string) error {
	if b.clipSync == nil {
		return nil
	}
	changed, err := b.clipSync.Write(text)
	if err != nil {
		return err
	}
	if changed && text != "" {
		if msg, mErr := BuildClipboardJSON(truncateClipboardUTF8(text, maxClipboardBytes)); mErr == nil {
			b.BroadcastTextExcept(msg, clientID)
		}
	}
	return nil
}

// PollClipboard checks ChangeCount() and pushes {t:"clip", text} when host clipboard changed.
func (b *V8Broadcaster) PollClipboard() (string, bool, error) {
	if b.clipSync == nil {
		return "", false, nil
	}
	text, changed, err := b.clipSync.Poll()
	if err != nil || !changed || text == "" {
		return text, false, err
	}
	msg, mErr := BuildClipboardJSON(text)
	if mErr != nil {
		return text, false, mErr
	}
	b.BroadcastText(msg)
	return text, true, nil
}

func (b *V8Broadcaster) clipboardLoop() {
	defer close(b.clipDoneCh)

	interval := b.cfg.ClipboardPollInterval
	if interval <= 0 {
		interval = DefaultClipboardPollInterval
	}

	for {
		select {
		case <-b.stopCh:
			return
		default:
		}

		if b.viewerCount() == 0 {
			select {
			case <-b.stopCh:
				return
			case <-b.clipWakeCh:
			}
			continue
		}

		ticker := time.NewTicker(interval)
		for {
			if b.viewerCount() == 0 {
				break
			}
			select {
			case <-b.stopCh:
				ticker.Stop()
				return
			case <-b.clipWakeCh:
				if b.viewerCount() == 0 {
					goto idleClip
				}
			case <-ticker.C:
				if b.viewerCount() == 0 {
					goto idleClip
				}
				_, _, _ = b.PollClipboard()
			}
		}
	idleClip:
		ticker.Stop()
	}
}

func (b *V8Broadcaster) audioLoop() {
	defer close(b.audioDoneCh)

	for {
		select {
		case <-b.stopCh:
			return
		default:
		}

		if b.viewerCount() == 0 {
			select {
			case <-b.stopCh:
				return
			case <-b.audioWakeCh:
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}

		var capRef FrameCapturer
		if !b.cfg.DemoAudio {
			b.mu.Lock()
			capRef = b.activeCapturer
			b.mu.Unlock()
			if capRef == nil {
				select {
				case <-b.stopCh:
					return
				case <-b.audioWakeCh:
				case <-time.After(50 * time.Millisecond):
				}
				continue
			}
		}

		src, err := b.cfg.AudioSourceFactory(b.cfg.DemoAudio, capRef)
		if err != nil {
			select {
			case <-b.stopCh:
				return
			case <-b.audioWakeCh:
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}
		if err := src.Start(); err != nil {
			_ = src.Stop()
			select {
			case <-b.stopCh:
				return
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}

		var opusEnc *DynamicOpusEncoder
		audioCodecName := "pcm16"
		if !b.cfg.DemoAudio || b.cfg.AudioOpus {
			enc, opusErr := TryOpenDynamicOpusEncoder(int(src.SampleRate()), int(src.Channels()), OpusDefaultBitrateBps)
			if opusErr == nil && enc != nil {
				opusEnc = enc
				audioCodecName = "opus"
			} else {
				log.Printf("pulse-v8-gpu: libopus unavailable (%v); streaming PCM16 over Wire 0x04", opusErr)
			}
		}

		b.mu.Lock()
		b.audioBackend = src.Backend()
		b.audioCodec = audioCodecName
		ctx, cancel := context.WithCancel(context.Background())
		b.audioCancel = cancel
		b.mu.Unlock()

		log.Printf("pulse-v8-gpu: audio active (%s %dHz %dch codec=%s -> Wire 0x04)", src.Backend(), src.SampleRate(), src.Channels(), audioCodecName)

		for {
			if b.viewerCount() == 0 {
				break
			}
			select {
			case <-b.stopCh:
				goto stopSource
			default:
			}
			pcm, tsUs, _, err := src.NextPCM(ctx)
			if err != nil {
				break
			}
			if len(pcm) == 0 {
				continue
			}
			codec := AudioCodecPCM16
			payload := pcm
			if opusEnc != nil {
				if c, encoded, encErr := opusEnc.Encode(pcm); encErr == nil && len(encoded) > 0 {
					codec = c
					payload = encoded
				}
			}
			seq := b.audioSeq.Add(1) - 1
			pkt := EncodeAudioFrame(AudioFrameHeader{
				Magic:       WireMagicAudio,
				Codec:       codec,
				Channels:    uint8(src.Channels()),
				FrameMs:     AudioDefaultFrameMs,
				SampleRate:  src.SampleRate(),
				Seq:         seq,
				ServerPtsUs: tsUs,
			}, payload)
			b.BroadcastBinary(pkt)
			b.audioFrames.Add(1)
			b.audioBytes.Add(uint64(len(pkt)))
		}

	stopSource:
		cancel()
		if opusEnc != nil {
			_ = opusEnc.Close()
		}
		b.mu.Lock()
		b.audioCancel = nil
		b.mu.Unlock()
		_ = src.Stop()
	}
}

func (b *V8Broadcaster) recordFrameStats(
	wireBytes uint64,
	grabUs, convUs, encUs uint64,
	isKey, isPaintover bool,
	effectiveCRF float32,
	bitrateKbps int,
	dirtyPct float64,
	dirtyRects int,
	hasDirty bool,
) {
	b.encodedCount.Add(1)
	b.bytesTotal.Add(wireBytes)
	for {
		cur := b.maxFrameBytes.Load()
		if wireBytes <= cur || b.maxFrameBytes.CompareAndSwap(cur, wireBytes) {
			break
		}
	}
	b.grabUsTotal.Add(grabUs)
	b.convertUsTotal.Add(convUs)
	b.encodeUsTotal.Add(encUs)
	if isKey {
		b.keyframeCount.Add(1)
	}
	if isPaintover {
		b.paintoverCount.Add(1)
	}
	b.lastCRFB.Store(math.Float32bits(effectiveCRF))
	if bitrateKbps > 0 {
		b.curBitrateKbps.Store(int32(bitrateKbps))
	}

	now := time.Now()
	smp := v8FrameSample{
		ts:         now,
		bytes:      wireBytes,
		grabUs:     grabUs,
		convertUs:  convUs,
		encUs:      encUs,
		dirtyPct:   dirtyPct,
		dirtyRects: dirtyRects,
		hasDirty:   hasDirty,
	}
	b.winMu.Lock()
	b.winSamples = append(b.winSamples, smp)
	b.recentSamples = append(b.recentSamples, smp)
	if len(b.recentSamples) > 30 {
		b.recentSamples = b.recentSamples[len(b.recentSamples)-30:]
	}
	b.winMu.Unlock()
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (b *V8Broadcaster) loop() {
	defer close(b.doneCh)

	frameInterval := time.Second / time.Duration(b.cfg.FPS)
	intervalMs := float64(frameInterval.Microseconds()) / 1000.0

	var nativeEnc FrameEncoder
	var scaledEnc FrameEncoder
	var activeEnc FrameEncoder
	var nativeScaler GPUFrameScaler
	var scaler GPUFrameScaler
	var scaleCtl *AdaptiveScaleController
	var capSrc FrameCapturer
	var lastFrame *CapturedFrame
	var curEpoch uint32
	var frameID uint32
	var nextTick time.Time
	var lastCaptureAt time.Time
	var lastTargetKbps int
	var nativeW, nativeH int
	var activeW, activeH int
	var scaledDown bool

	paceTimer := time.NewTimer(time.Hour)
	stopTimer(paceTimer)
	defer paceTimer.Stop()

	closePipeline := func() {
		b.mu.Lock()
		b.activeCapturer = nil
		b.mu.Unlock()
		if !b.cfg.DemoAudio {
			b.cancelActiveAudio()
		}
		if lastFrame != nil {
			lastFrame.Release()
			lastFrame = nil
		}
		if nativeScaler != nil {
			nativeScaler.Close()
			nativeScaler = nil
		}
		b.metalNative444fCSC.Store(false)
		if scaler != nil {
			scaler.Close()
			scaler = nil
		}
		if capSrc != nil {
			_ = capSrc.Stop()
			capSrc = nil
		}
		if scaledEnc != nil {
			_ = scaledEnc.Close()
			scaledEnc = nil
		}
		if nativeEnc != nil {
			_ = nativeEnc.Close()
			nativeEnc = nil
		}
		activeEnc = nil
		scaledDown = false
		lastTargetKbps = 0
	}
	defer closePipeline()

	applyAdaptiveSwitch := func(newW, newH int, nowScaled bool) {
		curCodec, curChroma := b.activeCodecChroma()
		if nowScaled {
			if scaledEnc == nil {
				se, err := b.cfg.EncoderFactory(EncoderConfig{
					Width:          newW,
					Height:         newH,
					FPS:            b.cfg.FPS,
					Codec:          curCodec,
					Chroma:         curChroma,
					BitrateKbps:    b.cfg.BitrateKbps,
					MaxBitrateKbps: b.cfg.MaxBitrateKbps,
					BaseCRF:        b.cfg.BaseCRF,
					LowLatency:     true,
				})
				if err != nil {
					log.Printf("pulse-v8-gpu: adaptive-scale encoder init (%dx%d) failed: %v", newW, newH, err)
					return
				}
				scaledEnc = se
			}
			if rc, ok := capSrc.(ResizeableCapturer); ok {
				if err := rc.SetTargetSize(newW, newH); err != nil {
					log.Printf("pulse-v8-gpu: adaptive-scale capturer resize (%dx%d) failed: %v", newW, newH, err)
				}
			} else if scaler == nil && b.cfg.ScalerFactory != nil {
				sc, err := b.cfg.ScalerFactory(newW, newH, curChroma)
				if err == nil {
					scaler = sc
				}
			}
			activeEnc = scaledEnc
		} else {
			if rc, ok := capSrc.(ResizeableCapturer); ok {
				_ = rc.SetTargetSize(nativeW, nativeH)
			}
			activeEnc = nativeEnc
		}
		activeW, activeH = newW, newH
		scaledDown = nowScaled
		b.mu.Lock()
		b.width = activeW
		b.height = activeH
		b.mu.Unlock()
		b.forceIDR.Store(true)
		log.Printf("pulse-v8-gpu: adaptive-scale switched -> %dx%d (scaledDown=%v)", activeW, activeH, scaledDown)
	}

	for {
		select {
		case <-b.stopCh:
			return
		default:
		}

		if b.viewerCount() == 0 {
			b.idle.Store(true)
			if nativeEnc != nil || capSrc != nil {
				closePipeline()
				log.Printf("pulse-v8-gpu: 0 viewers, closed capture + hardware encoder (0%% CPU)")
			}
			nextTick = time.Time{}
			lastCaptureAt = time.Time{}
			select {
			case <-b.stopCh:
				return
			case <-b.wakeCh:
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}

		if b.reconfigure.Swap(false) && (nativeEnc != nil || capSrc != nil) {
			closePipeline()
		}

		if capSrc == nil || nativeEnc == nil {
			closePipeline()

			curCodec, curChroma := b.activeCodecChroma()
			c, err := b.cfg.CapturerFactory(b.cfg.Width, b.cfg.Height, b.cfg.FPS, curChroma, b.cfg.Demo)
			if err != nil {
				log.Printf("pulse-v8-gpu: capturer init error: %v", err)
				select {
				case <-b.stopCh:
					return
				case <-time.After(1 * time.Second):
				}
				continue
			}
			if err := c.Start(); err != nil {
				_ = c.Stop()
				log.Printf("pulse-v8-gpu: capturer start error: %v", err)
				select {
				case <-b.stopCh:
					return
				case <-time.After(1 * time.Second):
				}
				continue
			}

			w, h := c.Dimensions()
			if w <= 0 || h <= 0 {
				w, h = b.cfg.Width, b.cfg.Height
			}

			e, err := b.cfg.EncoderFactory(EncoderConfig{
				Width:          w,
				Height:         h,
				FPS:            b.cfg.FPS,
				Codec:          curCodec,
				Chroma:         curChroma,
				BitrateKbps:    b.cfg.BitrateKbps,
				MaxBitrateKbps: b.cfg.MaxBitrateKbps,
				BaseCRF:        b.cfg.BaseCRF,
				LowLatency:     true,
			})
			if err != nil {
				_ = c.Stop()
				log.Printf("pulse-v8-gpu: encoder init error: %v", err)
				select {
				case <-b.stopCh:
					return
				case <-time.After(1 * time.Second):
				}
				continue
			}

			capSrc = c
			nativeEnc = e
			activeEnc = e
			nativeW, nativeH = w, h
			activeW, activeH = w, h
			scaledDown = false

			if !b.cfg.Demo && curChroma == Chroma444 && b.cfg.ScalerFactory != nil {
				if ns, nsErr := b.cfg.ScalerFactory(w, h, Chroma444); nsErr == nil && ns != nil {
					nativeScaler = ns
					b.metalNative444fCSC.Store(true)
				} else {
					b.metalNative444fCSC.Store(false)
					if nsErr != nil {
						log.Printf("pulse-v8-gpu: native Metal 444f CSC init warning (%dx%d): %v (falling back to raw 32BGRA)", w, h, nsErr)
					}
				}
			} else {
				b.metalNative444fCSC.Store(false)
			}

			if b.cfg.AdaptiveScale {
				scaleCtl = NewAdaptiveScaleController(AdaptiveScaleConfig{
					Enabled:        true,
					NativeWidth:    w,
					NativeHeight:   h,
					HighEncodeMs:   b.cfg.AdaptiveScaleThresholdMs,
					SettleDuration: b.cfg.AdaptiveScaleSettle,
				})
			} else {
				scaleCtl = nil
			}

			codecStr, profileStr := nativeEnc.CodecInfo()
			b.mu.Lock()
			b.width = w
			b.height = h
			b.codecStr = codecStr
			b.profileStr = profileStr
			b.encoderBackend = nativeEnc.Backend()
			b.captureBackend = capSrc.Backend()
			b.usingHW = nativeEnc.UsingHardware()
			b.scaleCtl = scaleCtl
			b.activeCapturer = capSrc
			b.mu.Unlock()
			b.wakeAudio()

			curEpoch = b.epoch.Add(1)
			frameID = 0
			lastTargetKbps = b.cfg.BitrateKbps
			nextTick = time.Time{}
			lastCaptureAt = time.Time{}
			b.forceIDR.Store(true)
			if b.helloDirty.Swap(false) {
				if rawHello, mErr := json.Marshal(b.BuildHello()); mErr == nil {
					b.BroadcastText(string(rawHello))
				}
			}

			log.Printf(
				"pulse-v8-gpu: pipeline active (%s -> %s hw=%v codec=%s %dx%d@%dfps bitrate=%dkbps adaptive_scale=%v metal_444f_csc=%v)",
				capSrc.Backend(),
				nativeEnc.Backend(),
				nativeEnc.UsingHardware(),
				codecStr,
				w,
				h,
				b.cfg.FPS,
				b.cfg.BitrateKbps,
				b.cfg.AdaptiveScale,
				b.metalNative444fCSC.Load(),
			)
		}

		// Frame pacing with 2.5ms input-woken capture preemption.
		if !nextTick.IsZero() && !b.forceIDR.Load() {
			for {
				rem := time.Until(nextTick)
				if rem <= 0 || b.viewerCount() == 0 || b.forceIDR.Load() {
					break
				}
				if b.inputWoke.Swap(false) {
					select {
					case <-b.wakeCh:
					default:
					}
					target := computeInputWakeTarget(time.Now(), lastCaptureAt, nextTick, frameInterval)
					if wait := time.Until(target); wait > 0 {
						paceTimer.Reset(wait)
						select {
						case <-b.stopCh:
							stopTimer(paceTimer)
							return
						case <-paceTimer.C:
						case <-b.wakeCh:
							stopTimer(paceTimer)
						}
					}
					break
				}
				paceTimer.Reset(rem)
				select {
				case <-b.stopCh:
					stopTimer(paceTimer)
					return
				case <-paceTimer.C:
				case <-b.wakeCh:
					stopTimer(paceTimer)
					if b.inputWoke.Swap(false) {
						target := computeInputWakeTarget(time.Now(), lastCaptureAt, nextTick, frameInterval)
						if wait := time.Until(target); wait > 0 {
							paceTimer.Reset(wait)
							select {
							case <-b.stopCh:
								stopTimer(paceTimer)
								return
							case <-paceTimer.C:
							case <-b.wakeCh:
								stopTimer(paceTimer)
							}
						}
						goto paced
					}
				}
			}
		}
	paced:
		if b.viewerCount() == 0 {
			continue
		}

		// voxl ACK-gated flow control: pause briefly (~4ms) when any active ACK-capable
		// client has >= 3 inflight frames and exceeds the network queue budget.
		if !b.forceIDR.Load() && b.flowCtl != nil && !b.flowCtl.FlowOK(time.Now(), intervalMs) {
			paceTimer.Reset(4 * time.Millisecond)
			select {
			case <-b.stopCh:
				stopTimer(paceTimer)
				return
			case <-paceTimer.C:
			case <-b.wakeCh:
				stopTimer(paceTimer)
			}
			continue
		}

		wantIDR := b.forceIDR.Swap(false)
		waitMs := 40
		if wantIDR && lastFrame != nil {
			// If we already hold the latest GPU surface and a client requested an IDR,
			// poll briefly for any brand-new frame without delaying keyframe recovery.
			waitMs = 2
		}

		frame, err := capSrc.WaitFrame(waitMs)
		if err == ErrNoFrameAvailable {
			if scaleCtl != nil {
				if changed, nw, nh, ns := scaleCtl.ObserveIdle(time.Now()); changed {
					applyAdaptiveSwitch(nw, nh, ns)
					wantIDR = true
				}
			}
			if wantIDR && lastFrame != nil {
				// Re-encode the retained zero-copy GPU surface for instant IDR delivery on a still screen.
				frame = lastFrame
			} else {
				if wantIDR {
					b.forceIDR.Store(true)
				}
				b.idle.Store(true)
				continue
			}
		} else if err != nil {
			log.Printf("pulse-v8-gpu: capture error: %v (reopening pipeline)", err)
			closePipeline()
			select {
			case <-b.stopCh:
				return
			case <-time.After(200 * time.Millisecond):
			}
			continue
		} else {
			if b.waitTracker != nil {
				b.waitTracker.RecordChange(time.Now())
			}
			// Replace retained latest frame cleanly (releasing the previous IOSurface).
			if lastFrame != nil && lastFrame != frame {
				lastFrame.Release()
			}
			lastFrame = frame
		}

		b.inputWoke.Store(false)
		captureTime := time.Now()
		lastCaptureAt = captureTime
		serverPtsUs := b.MonotonicPtsUs()
		frame.PtsUs = serverPtsUs

		if nextTick.IsZero() || captureTime.Before(nextTick) || captureTime.Sub(nextTick) > frameInterval*2 {
			nextTick = captureTime.Add(frameInterval)
		} else {
			nextTick = nextTick.Add(frameInterval)
		}

		b.idle.Store(false)

		// Apply voxl FlowController live bitrate & quality steering via VTSessionSetProperty.
		flowDelta := float32(0)
		if b.flowCtl != nil {
			flowDelta = b.flowCtl.EffectiveCRFDelta(captureTime)
		}
		dirtyPct := frame.DirtyPct
		if !frame.HasDirty {
			dirtyPct = 25.0
		}
		targetCRF, _ := ComputeAdaptiveCRF(b.cfg.BaseCRF, dirtyPct, flowDelta)
		targetKbps, targetQuality := ComputeTargetBitrateKbps(b.cfg.BitrateKbps, flowDelta)
		if targetKbps != lastTargetKbps {
			if err := activeEnc.UpdateRate(targetKbps, targetQuality); err == nil {
				lastTargetKbps = targetKbps
			}
		}

		encInput := frame
		encTarget := activeEnc
		var scaledFrame *CapturedFrame
		if scaledDown && (frame.Width != activeW || frame.Height != activeH) {
			if scaler != nil {
				if sf, sErr := scaler.Scale(frame); sErr == nil && sf != nil {
					scaledFrame = sf
					encInput = sf
				} else {
					encTarget = nativeEnc
				}
			} else {
				encTarget = nativeEnc
			}
		} else if !scaledDown && (frame.Width != nativeW || frame.Height != nativeH) {
			if scaledEnc != nil && frame.Width == activeW && frame.Height == activeH {
				encTarget = scaledEnc
			} else {
				encTarget = nativeEnc
			}
		}
		if scaledFrame == nil && encTarget == nativeEnc && nativeScaler != nil &&
			frame.Width == nativeW && frame.Height == nativeH &&
			!isNativePixelBuffer444f(frame.NativePixelBuffer) {
			if sf, sErr := nativeScaler.Scale(frame); sErr == nil && sf != nil {
				scaledFrame = sf
				encInput = sf
			}
		}

		encoded, err := encTarget.Encode(encInput, wantIDR)
		if scaledFrame != nil {
			scaledFrame.Release()
		}
		if err != nil {
			log.Printf("pulse-v8-gpu: encode error: %v (reopening pipeline)", err)
			closePipeline()
			select {
			case <-b.stopCh:
				return
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}
		if encoded == nil || len(encoded.Data) == 0 {
			continue
		}

		var flags byte
		if encoded.IsKeyframe {
			flags |= FlagV8IsKey
		}
		_, curChroma := b.activeCodecChroma()
		if encoded.Is444 || curChroma == Chroma444 {
			flags |= FlagV8Is444
		}

		w, h := encInput.Width, encInput.Height
		if w <= 0 || h <= 0 {
			w, h = b.Dimensions()
		}

		fid := frameID
		frameID++

		hdr := V8FrameHeader{
			Magic:       WireMagicV8,
			Flags:       flags,
			Width:       uint16(w),
			Height:      uint16(h),
			Epoch:       curEpoch,
			FrameID:     fid,
			ServerPtsUs: serverPtsUs,
			GrabConvUs:  encInput.GrabUs + encInput.ConvertUs,
			EncUs:       encoded.EncodeUs,
			CRFQ4:       EncodeCRFQ4(targetCRF),
		}
		pkt := EncodeV8Frame(hdr, encoded.Data)

		b.recordFrameStats(
			uint64(len(encoded.Data)),
			uint64(encInput.GrabUs),
			uint64(encInput.ConvertUs),
			uint64(encoded.EncodeUs),
			encoded.IsKeyframe,
			false,
			targetCRF,
			targetKbps,
			float64(encInput.DirtyPct),
			encInput.DirtyRects,
			encInput.HasDirty,
		)

		b.broadcastFrame(pkt, curEpoch, fid, encoded.IsKeyframe, time.Now())

		if scaleCtl != nil {
			if changed, nw, nh, ns := scaleCtl.ObserveEncode(
				time.Now(),
				float64(encoded.EncodeUs)/1000.0,
				encInput.DirtyPct,
				encInput.HasDirty,
			); changed {
				applyAdaptiveSwitch(nw, nh, ns)
			}
		}
	}
}

func (b *V8Broadcaster) Stats() V8Stats {
	b.mu.Lock()
	w, h, ws := b.width, b.height, len(b.clients)
	codec, profile := b.codecStr, b.profileStr
	chroma := b.chroma
	encBackend, capBackend := b.encoderBackend, b.captureBackend
	usingHW := b.usingHW
	wt := b.wtServer
	scaleCtl := b.scaleCtl
	audioBackend := b.audioBackend
	audioCodec := b.audioCodec
	b.mu.Unlock()

	var wtStats *WebTransportStats
	if wt != nil {
		snap := wt.Stats()
		wtStats = &snap
	}
	var scaleStats *AdaptiveScaleStats
	if scaleCtl != nil {
		snap := scaleCtl.Stats()
		scaleStats = &snap
	}

	enc := b.encodedCount.Load()
	var avgKB, avgGrab, avgConv, avgEnc float64
	if enc > 0 {
		avgKB = float64(b.bytesTotal.Load()) / float64(enc) / 1024.0
		avgGrab = float64(b.grabUsTotal.Load()) / float64(enc) / 1000.0
		avgConv = float64(b.convertUsTotal.Load()) / float64(enc) / 1000.0
		avgEnc = float64(b.encodeUsTotal.Load()) / float64(enc) / 1000.0
	}

	now := time.Now()
	b.winMu.Lock()
	cutoff := now.Add(-1 * time.Second)
	keep := 0
	for keep < len(b.winSamples) && b.winSamples[keep].ts.Before(cutoff) {
		keep++
	}
	if keep > 0 {
		b.winSamples = append(b.winSamples[:0], b.winSamples[keep:]...)
	}
	liveFrames := len(b.winSamples)
	var liveBytes uint64
	for _, s := range b.winSamples {
		liveBytes += s.bytes
	}
	var recGrab, recConv, recEnc, avgDirtyPct, avgDirtyRects float64
	if rn := len(b.recentSamples); rn > 0 {
		var gSum, cSum, eSum uint64
		var dSum float64
		var rSum, dCnt int
		for _, s := range b.recentSamples {
			gSum += s.grabUs
			cSum += s.convertUs
			eSum += s.encUs
			if s.hasDirty {
				dSum += s.dirtyPct
				rSum += s.dirtyRects
				dCnt++
			}
		}
		recGrab = float64(gSum) / float64(rn) / 1000.0
		recConv = float64(cSum) / float64(rn) / 1000.0
		recEnc = float64(eSum) / float64(rn) / 1000.0
		if dCnt > 0 {
			avgDirtyPct = dSum / float64(dCnt)
			avgDirtyRects = float64(rSum) / float64(dCnt)
		}
	}
	b.winMu.Unlock()

	liveFPS := float64(liveFrames)
	liveMbps := float64(liveBytes) * 8.0 / 1_000_000.0

	return V8Stats{
		Engine:        "v8-gpu-hw",
		Backend:       encBackend,
		Capture:       capBackend,
		UsingHW:       usingHW,
		Codec:         codec,
		Profile:       profile,
		Chroma:        string(chroma),
		AllowInput:    b.cfg.AllowInput,
		Width:         w,
		Height:        h,
		TargetFPS:     b.cfg.FPS,
		FPS:           liveFPS,
		LiveFPS:       liveFPS,
		Mbps:          liveMbps,
		LiveMbps:      liveMbps,
		GrabMs:        recGrab,
		ConvertMs:     recConv,
		EncMs:         recEnc,
		AvgGrabMs:     avgGrab,
		AvgConvertMs:  avgConv,
		AvgEncodeMs:   avgEnc,
		CPUPct:        b.cpu.Sample(),
		Idle:          b.idle.Load(),
		Encoded:       enc,
		BytesTotal:    b.bytesTotal.Load(),
		Keyframes:     b.keyframeCount.Load(),
		Paintovers:    b.paintoverCount.Load(),
		AvgKB:         avgKB,
		MaxKB:         float64(b.maxFrameBytes.Load()) / 1024.0,
		Epoch:         b.epoch.Load(),
		CRF:           math.Float32frombits(b.lastCRFB.Load()),
		BaseCRF:       b.cfg.BaseCRF,
		BitrateKbps:   int(b.curBitrateKbps.Load()),
		MaxKbps:       b.cfg.MaxBitrateKbps,
		AvgDirtyPct:   avgDirtyPct,
		AvgDirtyRects: avgDirtyRects,
		WSViewers:     ws,
		Flow:          b.flowCtl.Stats(),
		WebTransport:       wtStats,
		AdaptiveScale:      scaleStats,
		MetalNative444fCSC: b.metalNative444fCSC.Load(),
		AudioEnabled:       b.cfg.Audio || b.cfg.DemoAudio,
		AudioBackend:       audioBackend,
		AudioCodec:         audioCodec,
		AudioFrames:        b.audioFrames.Load(),
		AudioBytes:         b.audioBytes.Load(),
		CursorHash:         b.cursorHash.Load(),
		HideRemoteCursor:   b.cfg.HideRemoteCursor,
	}
}

func (b *V8Broadcaster) String() string {
	w, h := b.Dimensions()
	codec, _ := b.activeCodecChroma()
	return fmt.Sprintf(
		"V8Broadcaster(gpu %dx%d@%dfps codec=%s bitrate=%dkbps demo=%v)",
		w, h, b.cfg.FPS, codec, b.cfg.BitrateKbps, b.cfg.Demo,
	)
}
