package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	inputWakePaintLead  = 2500 * time.Microsecond
	inputWakeMinSpacing = 8 * time.Millisecond
	paintoverDelay      = 180 * time.Millisecond

	clipboardTimeout  = 500 * time.Millisecond
	maxClipboardBytes = 1 << 20
)

func computeInputWakeTarget(now, lastCaptureAt, nextTick time.Time) time.Time {
	target := now.Add(inputWakePaintLead)
	if !lastCaptureAt.IsZero() {
		if minAllowed := lastCaptureAt.Add(inputWakeMinSpacing); minAllowed.After(target) {
			target = minAllowed
		}
	}
	if target.After(nextTick) {
		target = nextTick
	}
	return target
}

func envWithDisplay(display string) []string {
	base := os.Environ()
	if display == "" {
		return base
	}
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if strings.HasPrefix(kv, "DISPLAY=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "DISPLAY="+display)
	return out
}

func parseXrandrQuery(output string) (string, map[string]bool) {
	var bestOutput string
	var bestModes map[string]bool
	bestIsPrimary := false

	var curOutput string
	var curModes map[string]bool
	curIsPrimary := false

	commit := func() {
		if curOutput == "" {
			return
		}
		if bestOutput == "" || (curIsPrimary && !bestIsPrimary) {
			bestOutput = curOutput
			bestModes = curModes
			bestIsPrimary = curIsPrimary
		}
	}

	for _, rawLine := range strings.Split(output, "\n") {
		if rawLine == "" {
			continue
		}
		if rawLine[0] == ' ' || rawLine[0] == '\t' {
			if curOutput != "" {
				fields := strings.Fields(rawLine)
				if len(fields) > 0 {
					curModes[fields[0]] = true
				}
			}
			continue
		}
		commit()
		curOutput = ""
		curModes = nil
		curIsPrimary = false

		fields := strings.Fields(rawLine)
		if len(fields) >= 2 && fields[1] == "connected" {
			curOutput = fields[0]
			curModes = make(map[string]bool)
			for _, f := range fields[2:] {
				if f == "primary" {
					curIsPrimary = true
					break
				}
			}
		}
	}
	commit()

	if bestModes == nil {
		bestModes = make(map[string]bool)
	}
	return bestOutput, bestModes
}

func parseModeline(output string) (string, []string, bool) {
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "Modeline ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 11 {
			continue
		}
		name := strings.Trim(fields[1], "\"")
		if name == "" {
			continue
		}
		args := make([]string, len(fields)-2)
		copy(args, fields[2:])
		return name, args, true
	}
	return "", nil, false
}

type V8FrameSink interface {
	ClientID() uint64
	SendFrame(packet []byte, epoch uint32, isKey bool) bool
	SendText(text string)
}

// V8CursorSink is optionally implemented by frame sinks that support binary 0x09 hardware cursor updates.
type V8CursorSink interface {
	SendCursor(packet []byte)
}

// V8FECSummary carries live adaptive Cauchy FEC metrics exposed in /api/stats.
type V8FECSummary struct {
	Adaptive     bool
	Regime       string
	OverheadPct  float64
	ParityShards uint64
}

type V8Stats struct {
	Engine          string    `json:"engine"`
	Codec           string    `json:"codec"`
	Profile         string    `json:"profile"`
	Chroma          string    `json:"chroma"`
	EncoderBackend  string    `json:"encoderBackend"`
	CaptureBackend  string    `json:"captureBackend"`
	Preset          string    `json:"preset"`
	IntraRefresh    bool      `json:"intra_refresh"`
	IntraRefreshCC  bool      `json:"intraRefresh"`
	Width           int       `json:"width"`
	Height          int       `json:"height"`
	TargetFPS       int       `json:"target_fps"`
	FPS             float64   `json:"fps"`
	LiveFPS         float64   `json:"live_fps"`
	Mbps            float64   `json:"mbps"`
	LiveMbps        float64   `json:"live_mbps"`
	GrabMs          float64   `json:"grab_ms"`
	ConvertMs       float64   `json:"convert_ms"`
	EncMs           float64   `json:"enc_ms"`
	AvgGrabMs       float64   `json:"avg_grab_ms"`
	AvgConvertMs    float64   `json:"avg_convert_ms"`
	AvgEncodeMs     float64   `json:"avg_encode_ms"`
	CPUPct          float64   `json:"cpu_pct"`
	Idle            bool      `json:"idle"`
	Encoded         uint64    `json:"encoded"`
	BytesTotal      uint64    `json:"bytes_total"`
	Keyframes       uint64    `json:"keyframes"`
	Paintovers      uint64    `json:"paintovers"`
	AvgKB           float64   `json:"avg_kb"`
	MaxKB           float64   `json:"max_kb"`
	Epoch           uint32    `json:"epoch"`
	CRF             float32   `json:"crf"`
	BaseCRF         float32   `json:"base_crf"`
	MaxKbps         int       `json:"max_kbps"`
	AvgDirtyPct     float64   `json:"avg_dirty_pct"`
	AvgDirtyRects   float64   `json:"avg_dirty_rects"`
	WSViewers       int       `json:"ws_viewers"`
	Flow            FlowStats `json:"flow"`
	FECRegime       string    `json:"fecRegime"`
	FECOverheadPct  float64   `json:"fecOverheadPct"`
	FECParityShards uint64    `json:"fecParityShards"`
	RecoveryCount   uint64    `json:"recoveryCount"`
	CursorHash      uint32    `json:"cursorHash"`
	ScrollAckSeq    uint64    `json:"scrollAckSeq"`
}

type v8FrameAcceptChecker interface {
	CanAcceptFrame(epoch uint32, isKey bool) bool
}

type pendingScrollEntry struct {
	seq        uint64
	dx         float64
	dy         float64
	recordedAt time.Time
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
	display   string
	preset    string
	fps       int
	baseCRF   float32
	maxKbps   int
	startedAt time.Time

	mu             sync.Mutex
	resizeMu       sync.Mutex
	width          int
	height         int
	engine         string
	codec          string
	profile        string
	chromaMode     string
	encoderBackend string
	captureBackend string
	clients        map[uint64]V8FrameSink
	clientsNo444   map[uint64]struct{}
	wakeCh         chan struct{}
	stopCh         chan struct{}
	loopDone       chan struct{}
	loopStarted    atomic.Bool
	closeOnce      sync.Once
	fecStatsFn     func() V8FECSummary

	cursorMu       sync.Mutex
	cursorPlane    *CursorPlane
	cursorPollStop chan struct{}
	cursorPollWake chan struct{}
	lastCursorPkt  []byte
	cursorHash     atomic.Uint32

	scrollMu          sync.Mutex
	pendingScroll     map[uint64]pendingScrollEntry
	scrollAckSeq      atomic.Uint64
	lastChangedRect   [4]int
	hasChangedRect    bool

	audioMu          sync.Mutex
	audioBroadcaster *DesktopAudioBroadcaster

	ackMu        sync.Mutex
	lastAckedFid map[uint64]uint32

	clipMu        sync.Mutex
	lastClip      string
	setClipFn     func(display, text string) error
	getClipFn     func(display string) (string, error)
	applyResizeFn func(display string, width, height, fps int) error

	nextClientID atomic.Uint64
	flowCtl      *FlowController
	waitTracker  *ScreenWaitTracker

	forceIDR           atomic.Bool
	reopenRequested    atomic.Bool
	intraRefresh       atomic.Bool
	intraRefreshDirty  atomic.Bool
	chroma444          atomic.Bool
	chromaDirty        atomic.Bool
	ltrRecoveryPending atomic.Bool
	ltrAckedFrameID    atomic.Uint32
	recoveryCount      atomic.Uint64
	inputWoke          atomic.Bool
	idle               atomic.Bool
	epoch              atomic.Uint32
	lastCRFB           atomic.Uint32

	encodedCount   atomic.Uint64
	keyframeCount  atomic.Uint64
	paintoverCount atomic.Uint64
	bytesTotal     atomic.Uint64
	maxFrameBytes  atomic.Uint64
	grabUsTotal    atomic.Uint64
	convertUsTotal atomic.Uint64
	encodeUsTotal  atomic.Uint64

	winMu         sync.Mutex
	winSamples    []v8FrameSample
	recentSamples []v8FrameSample
	cpu           cpuSampler
}

func newV8BroadcasterBase(
	display string,
	preset string,
	width, height, fps int,
	baseCRF float32,
	maxKbps int,
) *V8Broadcaster {
	if fps <= 0 {
		fps = 60
	}
	if preset == "" {
		preset = DefaultPreset
	}
	if baseCRF <= 0 {
		baseCRF = DefaultBaseCRF
	}
	if maxKbps <= 0 {
		maxKbps = DefaultMaxKbps
	}
	b := &V8Broadcaster{
		display:        display,
		preset:         preset,
		fps:            fps,
		baseCRF:        baseCRF,
		maxKbps:        maxKbps,
		startedAt:      time.Now(),
		width:          width,
		height:         height,
		engine:         "v8-h264-high444",
		codec:          CodecHigh444,
		profile:        ProfileHigh444,
		chromaMode:     "auto",
		encoderBackend: "libx264-444",
		captureBackend: "x11-shm",
		clients:        make(map[uint64]V8FrameSink),
		clientsNo444:   make(map[uint64]struct{}),
		wakeCh:         make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
		loopDone:       make(chan struct{}),
		cursorPollWake: make(chan struct{}, 1),
		pendingScroll:  make(map[uint64]pendingScrollEntry),
		lastAckedFid:   make(map[uint64]uint32),
		setClipFn:      SetClipboard,
		getClipFn:      GetClipboard,
		applyResizeFn:  ApplyDisplayResize,
		flowCtl:        NewFlowController(),
		waitTracker:    NewScreenWaitTracker(),
	}
	b.idle.Store(true)
	b.chroma444.Store(true)
	b.lastCRFB.Store(math.Float32bits(baseCRF))
	return b
}

func NewV8Broadcaster(
	display string,
	preset string,
	width, height, fps int,
	baseCRF float32,
	maxKbps int,
) *V8Broadcaster {
	b := newV8BroadcasterBase(display, preset, width, height, fps, baseCRF, maxKbps)
	b.loopStarted.Store(true)
	go func() {
		defer close(b.loopDone)
		b.loop()
	}()
	return b
}

// SetBackendInfo updates the active engine, codec, profile, and capture/encoder backend labels
// exposed in HelloMessage and /api/stats.
func (b *V8Broadcaster) SetBackendInfo(engine, codec, profile, encoderBackend, captureBackend string) {
	b.mu.Lock()
	if engine != "" {
		b.engine = engine
	}
	if codec != "" {
		b.codec = codec
	}
	if profile != "" {
		b.profile = profile
	}
	if encoderBackend != "" {
		b.encoderBackend = encoderBackend
	}
	if captureBackend != "" {
		b.captureBackend = captureBackend
	}
	b.mu.Unlock()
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

func (b *V8Broadcaster) IntraRefresh() bool {
	return b.intraRefresh.Load()
}

func (b *V8Broadcaster) SetIntraRefresh(enabled bool) {
	if b.intraRefresh.Swap(enabled) == enabled {
		return
	}
	b.intraRefreshDirty.Store(true)
	b.forceIDR.Store(true)
	b.wake()
}

// Chroma444 reports whether the broadcaster is currently encoding 4:4:4 (true) or 4:2:0 (false).
func (b *V8Broadcaster) Chroma444() bool {
	return b.chroma444.Load()
}

// Chroma returns the active chroma string ("444" or "420").
func (b *V8Broadcaster) Chroma() string {
	if b.chroma444.Load() {
		return Chroma444
	}
	return Chroma420
}

// SetChromaMode sets the configured chroma policy ("auto", "444", or "420").
// In "auto" mode the broadcaster encodes 4:4:4 by default and switches to 4:2:0 while
// any connected client reports h264_444:false.
func (b *V8Broadcaster) SetChromaMode(mode string) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "420", "i420", "yuv420", "4:2:0":
		mode = Chroma420
	case "444", "i444", "yuv444", "4:4:4":
		mode = Chroma444
	default:
		mode = "auto"
	}
	b.mu.Lock()
	b.chromaMode = mode
	changed := b.reconcileChromaLocked()
	b.mu.Unlock()
	if changed {
		b.onChromaSwitched()
	}
}

// SetClientCaps records a viewer's H.264 4:4:4 decode capability and switches the
// active chroma profile smoothly between High 4:4:4 (avc1.F40028) and High 4:2:0 (avc1.640028).
func (b *V8Broadcaster) SetClientCaps(clientID uint64, supports444 bool) {
	if clientID == 0 {
		return
	}
	b.mu.Lock()
	if supports444 {
		delete(b.clientsNo444, clientID)
	} else {
		if b.clientsNo444 == nil {
			b.clientsNo444 = make(map[uint64]struct{})
		}
		b.clientsNo444[clientID] = struct{}{}
	}
	changed := b.reconcileChromaLocked()
	b.mu.Unlock()
	if changed {
		b.onChromaSwitched()
	}
}

func (b *V8Broadcaster) reconcileChromaLocked() bool {
	var want444 bool
	switch b.chromaMode {
	case Chroma420:
		want444 = false
	case Chroma444:
		want444 = true
	default:
		want444 = len(b.clientsNo444) == 0
	}
	if want444 == b.chroma444.Load() {
		return false
	}
	b.chroma444.Store(want444)
	if want444 {
		b.codec = CodecHigh444
		b.profile = ProfileHigh444
		if b.encoderBackend == "libx264-420" || b.encoderBackend == "libx264-444" || b.encoderBackend == "" {
			b.engine = "v8-h264-high444"
			b.encoderBackend = "libx264-444"
		}
	} else {
		b.codec = CodecHigh420
		b.profile = ProfileHigh420
		if b.encoderBackend == "libx264-444" || b.encoderBackend == "libx264-420" || b.encoderBackend == "" {
			b.engine = "v8-h264-high420"
			b.encoderBackend = "libx264-420"
		}
	}
	b.chromaDirty.Store(true)
	b.forceIDR.Store(true)
	return true
}

func (b *V8Broadcaster) onChromaSwitched() {
	if b.viewerCount() > 0 {
		if raw, err := json.Marshal(b.BuildHello()); err == nil {
			b.BroadcastText(string(raw))
		}
	}
	b.wake()
}

// SetClientPaused marks a viewer as paused (hidden tab) or resumed (visible tab).
func (b *V8Broadcaster) SetClientPaused(clientID uint64, paused bool) {
	if b.flowCtl != nil {
		b.flowCtl.SetClientPaused(clientID, paused)
	}
	if !paused {
		b.RequestKeyframe()
		return
	}
	b.wake()
}

// SetFECStatsProvider attaches a live adaptive FEC telemetry callback (e.g. from WebTransportV8Server).
func (b *V8Broadcaster) SetFECStatsProvider(fn func() V8FECSummary) {
	b.mu.Lock()
	b.fecStatsFn = fn
	b.mu.Unlock()
}

// SetAudioBroadcaster attaches a DesktopAudioBroadcaster so WebSocket viewers also receive 0x04 audio frames.
func (b *V8Broadcaster) SetAudioBroadcaster(ab *DesktopAudioBroadcaster) {
	b.audioMu.Lock()
	b.audioBroadcaster = ab
	b.audioMu.Unlock()
}

// AudioBroadcaster returns the attached DesktopAudioBroadcaster, if any.
func (b *V8Broadcaster) AudioBroadcaster() *DesktopAudioBroadcaster {
	b.audioMu.Lock()
	defer b.audioMu.Unlock()
	return b.audioBroadcaster
}

// SetCursorPlane attaches the 0x09 hardware cursor plane and starts a lightweight 30 Hz
// polling loop when XFixes cursor capture is available.
func (b *V8Broadcaster) SetCursorPlane(cp *CursorPlane) {
	b.cursorMu.Lock()
	if b.cursorPollStop != nil {
		close(b.cursorPollStop)
		b.cursorPollStop = nil
	}
	b.cursorPlane = cp
	var stopCh chan struct{}
	if cp != nil && cp.Available() {
		stopCh = make(chan struct{})
		b.cursorPollStop = stopCh
	}
	b.cursorMu.Unlock()

	if cp != nil {
		if pkt, changed, err := cp.Poll(); err == nil && changed && len(pkt) > 0 {
			b.BroadcastCursor(pkt)
		} else if cached := cp.LastPacket(); len(cached) >= CursorWireHeaderLen && cached[0] == WireMagicCursor {
			b.storeCursorPacket(cached)
		}
	}

	if stopCh == nil {
		return
	}

	go func() {
		ticker := time.NewTicker(33 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-b.stopCh:
				return
			case <-ticker.C:
			case <-b.cursorPollWake:
			}
			if b.viewerCount() == 0 {
				continue
			}
			if pkt, changed, err := cp.Poll(); err == nil && changed && len(pkt) > 0 {
				b.BroadcastCursor(pkt)
			}
		}
	}()
}

func (b *V8Broadcaster) storeCursorPacket(pkt []byte) ([]byte, uint32) {
	if len(pkt) < CursorWireHeaderLen || pkt[0] != WireMagicCursor {
		return nil, 0
	}
	cp := make([]byte, len(pkt))
	copy(cp, pkt)
	hash := binary.LittleEndian.Uint32(cp[9:13])
	b.cursorMu.Lock()
	b.lastCursorPkt = cp
	b.cursorMu.Unlock()
	b.cursorHash.Store(hash)
	return cp, hash
}

// BroadcastCursor caches a 0x09 binary cursor shape packet and pushes it to all connected clients.
func (b *V8Broadcaster) BroadcastCursor(pkt []byte) {
	cp, _ := b.storeCursorPacket(pkt)
	if len(cp) == 0 {
		return
	}
	for _, s := range b.snapshotClients() {
		if cs, ok := s.(V8CursorSink); ok {
			cs.SendCursor(cp)
		}
	}
}

// LastCursorPacket returns a copy of the latest cached 0x09 cursor packet, if any.
func (b *V8Broadcaster) LastCursorPacket() []byte {
	b.cursorMu.Lock()
	raw := b.lastCursorPkt
	cpPlane := b.cursorPlane
	b.cursorMu.Unlock()

	if len(raw) == 0 && cpPlane != nil {
		if pkt, changed, err := cpPlane.Poll(); err == nil && changed && len(pkt) > 0 {
			cp, _ := b.storeCursorPacket(pkt)
			return cp
		}
		if cached := cpPlane.LastPacket(); len(cached) >= CursorWireHeaderLen && cached[0] == WireMagicCursor {
			cp, _ := b.storeCursorPacket(cached)
			return cp
		}
		return nil
	}
	if len(raw) == 0 {
		return nil
	}
	cp := make([]byte, len(raw))
	copy(cp, raw)
	return cp
}

// CursorHash returns the FNV-1a hash of the active cached 0x09 cursor shape.
func (b *V8Broadcaster) CursorHash() uint32 {
	return b.cursorHash.Load()
}

// RecordPendingScroll registers a client's sequenced wheel event so the next dispatched frame
// emits a matching scrollAck message for exact 0.00 px Scroll Timewarp reconciliation.
func (b *V8Broadcaster) RecordPendingScroll(clientID uint64, seq uint64, dx, dy float64) {
	if seq == 0 {
		return
	}
	b.scrollMu.Lock()
	cur := b.pendingScroll[clientID]
	if seq > cur.seq {
		cur.seq = seq
	}
	cur.dx += dx
	cur.dy += dy
	cur.recordedAt = time.Now()
	b.pendingScroll[clientID] = cur
	b.scrollMu.Unlock()
}

func (b *V8Broadcaster) peekPendingScroll(clientID uint64) (pendingScrollEntry, bool) {
	b.scrollMu.Lock()
	entry, ok := b.pendingScroll[clientID]
	b.scrollMu.Unlock()
	return entry, ok
}

func (b *V8Broadcaster) consumePendingScroll(clientID uint64, sent pendingScrollEntry) {
	b.scrollMu.Lock()
	cur, ok := b.pendingScroll[clientID]
	if ok {
		if cur.seq <= sent.seq {
			delete(b.pendingScroll, clientID)
		} else {
			cur.dx -= sent.dx
			cur.dy -= sent.dy
			b.pendingScroll[clientID] = cur
		}
	}
	b.scrollMu.Unlock()
}

func (b *V8Broadcaster) recordScrollAckSeq(seq uint64) {
	for {
		cur := b.scrollAckSeq.Load()
		if seq <= cur || b.scrollAckSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// ScrollAckSeq returns the highest scrollAck sequence emitted by the broadcaster.
func (b *V8Broadcaster) ScrollAckSeq() uint64 {
	return b.scrollAckSeq.Load()
}

// RecoveryCount returns the total number of LTR / intra-refresh recoveries triggered.
func (b *V8Broadcaster) RecoveryCount() uint64 {
	return b.recoveryCount.Load()
}

func (b *V8Broadcaster) syncEngineRecoveryCount(engineRecoveries uint64) {
	for {
		cur := b.recoveryCount.Load()
		if engineRecoveries <= cur || b.recoveryCount.CompareAndSwap(cur, engineRecoveries) {
			return
		}
	}
}

// Close stops background polling and capture goroutines cleanly.
func (b *V8Broadcaster) Close() {
	b.closeOnce.Do(func() {
		b.cursorMu.Lock()
		if b.cursorPollStop != nil {
			close(b.cursorPollStop)
			b.cursorPollStop = nil
		}
		b.cursorMu.Unlock()
		close(b.stopCh)
		b.wake()
		if b.loopStarted.Load() {
			<-b.loopDone
		}
	})
}

// RequestResize clamps (w, h) to [320..3840]x[240..2160] even, attempts a best-effort
// XRandR display resize on Linux, updates the target geometry, and signals the capture
// loop to reopen V8Engine at the new resolution and emit an immediate IDR keyframe.
func (b *V8Broadcaster) RequestResize(w, h int) (int, int) {
	cw, ch := ClampResizeDimensions(w, h)

	b.resizeMu.Lock()
	defer b.resizeMu.Unlock()

	b.mu.Lock()
	same := b.width == cw && b.height == ch
	resizeFn := b.applyResizeFn
	b.mu.Unlock()
	if same {
		return cw, ch
	}

	if resizeFn != nil {
		if err := resizeFn(b.display, cw, ch, b.fps); err != nil {
			log.Printf("v8-resize: display resize %dx%d best-effort notice: %v", cw, ch, err)
		}
	}

	b.mu.Lock()
	b.width = cw
	b.height = ch
	b.mu.Unlock()

	b.reopenRequested.Store(true)
	b.forceIDR.Store(true)
	b.wake()
	return cw, ch
}

func (b *V8Broadcaster) BuildHello() HelloMessage {
	ab := b.AudioBroadcaster()
	hasAudio := ab != nil && ab.Stats().Available

	b.mu.Lock()
	w, h := b.width, b.height
	codec := b.codec
	profile := b.profile
	b.mu.Unlock()
	is444 := b.chroma444.Load()
	chroma := Chroma444
	if !is444 {
		chroma = Chroma420
	}
	if codec == "" {
		if is444 {
			codec = CodecHigh444
		} else {
			codec = CodecHigh420
		}
	}
	if profile == "" {
		if is444 {
			profile = ProfileHigh444
		} else {
			profile = ProfileHigh420
		}
	}
	return HelloMessage{
		Type:       "hello",
		Codec:      codec,
		Profile:    profile,
		Chroma:     chroma,
		W:          w,
		H:          h,
		FPS:        b.fps,
		Audio:      hasAudio,
		AllowInput: true,
	}
}

func (b *V8Broadcaster) wake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *V8Broadcaster) RequestKeyframe() {
	b.forceIDR.Store(true)
	b.wake()
}

// RequestRecovery triggers an H.264 intra-refresh wave or LTR DPB rollback when intra-refresh
// is enabled (or an acked frame ID is known), avoiding an IDR keyframe spike on packet loss.
func (b *V8Broadcaster) RequestRecovery(clientID uint64, ackedFrameID uint32) {
	if ackedFrameID == 0 {
		b.ackMu.Lock()
		ackedFrameID = b.lastAckedFid[clientID]
		b.ackMu.Unlock()
	}
	if b.intraRefresh.Load() || ackedFrameID > 0 {
		b.ltrAckedFrameID.Store(ackedFrameID)
		b.ltrRecoveryPending.Store(true)
		b.recoveryCount.Add(1)
		b.wake()
		return
	}
	b.RequestKeyframe()
}

func (b *V8Broadcaster) NotifyActivity() {
	b.inputWoke.Store(true)
	select {
	case b.cursorPollWake <- struct{}{}:
	default:
	}
	b.wake()
}

func (b *V8Broadcaster) AddClient(s V8FrameSink) {
	id := s.ClientID()
	b.mu.Lock()
	b.clients[id] = s
	b.mu.Unlock()
	if cs, ok := s.(V8CursorSink); ok {
		if pkt := b.LastCursorPacket(); len(pkt) > 0 {
			cs.SendCursor(pkt)
		}
	}
	b.RequestKeyframe()
}

func (b *V8Broadcaster) RemoveClient(s V8FrameSink) {
	id := s.ClientID()
	if b.flowCtl != nil {
		b.flowCtl.RemoveClient(id)
	}
	b.scrollMu.Lock()
	delete(b.pendingScroll, id)
	b.scrollMu.Unlock()
	b.ackMu.Lock()
	delete(b.lastAckedFid, id)
	b.ackMu.Unlock()
	b.mu.Lock()
	delete(b.clients, id)
	delete(b.clientsNo444, id)
	chromaChanged := b.reconcileChromaLocked()
	b.mu.Unlock()
	if chromaChanged {
		b.onChromaSwitched()
		return
	}
	b.wake()
}

func (b *V8Broadcaster) OnClientFrameAck(clientID uint64, epoch, fid uint32) {
	b.ackMu.Lock()
	b.lastAckedFid[clientID] = fid
	b.ackMu.Unlock()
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

func (b *V8Broadcaster) BroadcastText(text string) {
	sinks := b.snapshotClients()
	for _, s := range sinks {
		s.SendText(text)
	}
}

// SetClipboard writes client clipboard text into the host X11 clipboard and records
// it to avoid echoing the same payload back during host clipboard polling.
func (b *V8Broadcaster) SetClipboard(text string) error {
	b.clipMu.Lock()
	b.lastClip = text
	fn := b.setClipFn
	b.clipMu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(b.display, text)
}

// SeedClipboard records the current host clipboard without broadcasting it to clients.
func (b *V8Broadcaster) SeedClipboard() {
	b.clipMu.Lock()
	fn := b.getClipFn
	b.clipMu.Unlock()
	if fn == nil {
		return
	}
	text, err := fn(b.display)
	if err != nil {
		return
	}
	b.clipMu.Lock()
	b.lastClip = text
	b.clipMu.Unlock()
}

// PollClipboard reads the host clipboard and pushes {t:"clip", text} to all connected
// clients whenever new non-empty text differs from the last observed clipboard value.
func (b *V8Broadcaster) PollClipboard() (string, bool, error) {
	b.clipMu.Lock()
	fn := b.getClipFn
	b.clipMu.Unlock()
	if fn == nil {
		return "", false, nil
	}
	text, err := fn(b.display)
	if err != nil || text == "" {
		return "", false, err
	}
	b.clipMu.Lock()
	if text == b.lastClip {
		b.clipMu.Unlock()
		return text, false, nil
	}
	b.lastClip = text
	b.clipMu.Unlock()

	raw, marshalErr := json.Marshal(ClipboardMessage{Type: "clip", Text: text})
	if marshalErr != nil {
		return text, false, marshalErr
	}
	b.BroadcastText(string(raw))
	return text, true, nil
}

// ClipboardText returns the current host clipboard text (falling back to last recorded value).
func (b *V8Broadcaster) ClipboardText() (string, error) {
	b.clipMu.Lock()
	fn := b.getClipFn
	last := b.lastClip
	b.clipMu.Unlock()
	if fn != nil {
		text, err := fn(b.display)
		if err != nil {
			return last, err
		}
		if text != "" {
			return text, nil
		}
	}
	return last, nil
}

func (b *V8Broadcaster) SetLastChangedRect(x, y, w, h int, valid bool) {
	b.scrollMu.Lock()
	b.hasChangedRect = valid
	if valid {
		b.lastChangedRect = [4]int{x, y, w, h}
	} else {
		b.lastChangedRect = [4]int{}
	}
	b.scrollMu.Unlock()
}

func (b *V8Broadcaster) lastScrollRectSnapshot() ([4]int, bool) {
	b.scrollMu.Lock()
	r, ok := b.lastChangedRect, b.hasChangedRect
	b.scrollMu.Unlock()
	return r, ok
}

func (b *V8Broadcaster) broadcastFrame(pkt []byte, epoch, fid uint32, isKey bool, sentAt time.Time) {
	sinks := b.snapshotClients()
	changedRect, hasRect := b.lastScrollRectSnapshot()
	for _, s := range sinks {
		accepts := true
		if checker, ok := s.(v8FrameAcceptChecker); ok {
			accepts = checker.CanAcceptFrame(epoch, isKey)
		}
		var pending pendingScrollEntry
		hasPending := false
		if accepts {
			pending, hasPending = b.peekPendingScroll(s.ClientID())
			if hasPending {
				ackMsg := ScrollAckMessage{
					Type:      "scrollAck",
					ScrollSeq: pending.seq,
					Seq:       pending.seq,
					ActualDx:  pending.dx,
					ActualDy:  pending.dy,
					DX:        pending.dx,
					DY:        pending.dy,
				}
				if hasRect {
					moved := changedRect[2] >= 96 && changedRect[3] >= 64
					ackMsg.Moved = &moved
					if moved {
						ackMsg.Rect = []int{changedRect[0], changedRect[1], changedRect[2], changedRect[3]}
					}
				}
				if raw, err := json.Marshal(ackMsg); err == nil {
					s.SendText(string(raw))
				}
			}
		}
		if s.SendFrame(pkt, epoch, isKey) {
			if hasPending {
				b.consumePendingScroll(s.ClientID(), pending)
				b.recordScrollAckSeq(pending.seq)
			}
			if b.flowCtl != nil {
				b.flowCtl.OnFrameSent(s.ClientID(), epoch, fid, len(pkt), sentAt)
			}
		}
	}
}

func (b *V8Broadcaster) recordFrameStats(
	wireBytes uint64,
	grabUs, convUs, encUs uint64,
	isKey, isPaintover bool,
	effectiveCRF float32,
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

func (b *V8Broadcaster) Stats() V8Stats {
	b.mu.Lock()
	w, h, ws := b.width, b.height, len(b.clients)
	engine := b.engine
	codec := b.codec
	profile := b.profile
	encoderBackend := b.encoderBackend
	captureBackend := b.captureBackend
	fecFn := b.fecStatsFn
	b.mu.Unlock()
	if engine == "" {
		engine = "v8-h264-high444"
	}
	if codec == "" {
		codec = CodecHigh444
	}
	if profile == "" {
		profile = ProfileHigh444
	}
	if encoderBackend == "" {
		encoderBackend = "libx264-444"
	}
	if captureBackend == "" {
		captureBackend = "x11-shm"
	}

	fec := V8FECSummary{Adaptive: true, Regime: FECRegimeClean.String()}
	if fecFn != nil {
		fec = fecFn()
		if fec.Regime == "" {
			fec.Regime = FECRegimeClean.String()
		}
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
	ir := b.intraRefresh.Load()

	return V8Stats{
		Engine:          engine,
		Codec:           codec,
		Profile:         profile,
		Chroma:          b.Chroma(),
		EncoderBackend:  encoderBackend,
		CaptureBackend:  captureBackend,
		Preset:          b.preset,
		IntraRefresh:    ir,
		IntraRefreshCC:  ir,
		Width:           w,
		Height:          h,
		TargetFPS:       b.fps,
		FPS:             liveFPS,
		LiveFPS:         liveFPS,
		Mbps:            liveMbps,
		LiveMbps:        liveMbps,
		GrabMs:          recGrab,
		ConvertMs:       recConv,
		EncMs:           recEnc,
		AvgGrabMs:       avgGrab,
		AvgConvertMs:    avgConv,
		AvgEncodeMs:     avgEnc,
		CPUPct:          b.cpu.Sample(),
		Idle:            b.idle.Load(),
		Encoded:         enc,
		BytesTotal:      b.bytesTotal.Load(),
		Keyframes:       b.keyframeCount.Load(),
		Paintovers:      b.paintoverCount.Load(),
		AvgKB:           avgKB,
		MaxKB:           float64(b.maxFrameBytes.Load()) / 1024.0,
		Epoch:           b.epoch.Load(),
		CRF:             math.Float32frombits(b.lastCRFB.Load()),
		BaseCRF:         b.baseCRF,
		MaxKbps:         b.maxKbps,
		AvgDirtyPct:     avgDirtyPct,
		AvgDirtyRects:   avgDirtyRects,
		WSViewers:       ws,
		Flow:            b.flowCtl.Stats(),
		FECRegime:       fec.Regime,
		FECOverheadPct:  fec.OverheadPct,
		FECParityShards: fec.ParityShards,
		RecoveryCount:   b.recoveryCount.Load(),
		CursorHash:      b.cursorHash.Load(),
		ScrollAckSeq:    b.scrollAckSeq.Load(),
	}
}

func (b *V8Broadcaster) String() string {
	w, h := b.Dimensions()
	return fmt.Sprintf(
		"V8Broadcaster(%s %dx%d@%dfps preset=%s intra_refresh=%v crf=%.1f max=%dkbps)",
		b.display,
		w,
		h,
		b.fps,
		b.preset,
		b.intraRefresh.Load(),
		b.baseCRF,
		b.maxKbps,
	)
}
