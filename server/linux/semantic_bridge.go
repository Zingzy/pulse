package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

const (
	defaultCDPBaseURL        = "http://127.0.0.1:9223"
	defaultSemanticPoll      = 250 * time.Millisecond
	defaultSemanticIdlePoll  = 750 * time.Millisecond
	defaultSemanticReconnect = 2 * time.Second
	maxSemanticReconnect     = 5 * time.Second
	semanticTargetRescanGap  = 2 * time.Second
	semanticInputRefreshWait = 35 * time.Millisecond
	maxSemanticVideos        = 8
	maxSmoothWheelDeltaPx    = 4000.0
	maxSemanticFontFamilyLen = 96
)

type SemanticScroll struct {
	X0            int      `json:"x0"`
	Y0            int      `json:"y0"`
	X1            int      `json:"x1"`
	Y1            int      `json:"y1"`
	ScrollTop     float64  `json:"scrollTop"`
	MaxScrollTop  float64  `json:"maxScrollTop"`
	ScrollLeft    float64  `json:"scrollLeft,omitempty"`
	MaxScrollLeft float64  `json:"maxScrollLeft,omitempty"`
	BgRgb         [3]uint8 `json:"bgRgb"`
	YOff          int      `json:"yOff,omitempty"`
	CanScrollUp   bool     `json:"canScrollUp"`
	CanScrollDown bool     `json:"canScrollDown"`
}

type SemanticCaret struct {
	X          int      `json:"x"`
	Y          int      `json:"y"`
	H          int      `json:"h"`
	FontSize   float64  `json:"fontSize,omitempty"`
	FontFamily string   `json:"fontFamily,omitempty"`
	FgRgb      [3]uint8 `json:"fgRgb,omitempty"`
	BgRgb      [3]uint8 `json:"bgRgb,omitempty"`
	IsPassword bool     `json:"isPassword"`
	BoxX0      int      `json:"boxX0,omitempty"`
	BoxY0      int      `json:"boxY0,omitempty"`
	BoxX1      int      `json:"boxX1,omitempty"`
	BoxY1      int      `json:"boxY1,omitempty"`
}

type SemanticVideo struct {
	X0      int  `json:"x0"`
	Y0      int  `json:"y0"`
	X1      int  `json:"x1"`
	Y1      int  `json:"y1"`
	Playing bool `json:"playing"`
	VW      int  `json:"vw"`
	VH      int  `json:"vh"`
}

type SemanticMessage struct {
	Type        string          `json:"t"`
	Seq         uint64          `json:"seq"`
	Active      bool            `json:"active"`
	SmoothWheel bool            `json:"smoothWheel"`
	DPR         float64         `json:"dpr,omitempty"`
	ViewportX0  int             `json:"vpX0,omitempty"`
	ViewportY0  int             `json:"vpY0,omitempty"`
	ViewportX1  int             `json:"vpX1,omitempty"`
	ViewportY1  int             `json:"vpY1,omitempty"`
	Scroll      *SemanticScroll `json:"scroll,omitempty"`
	Caret       *SemanticCaret  `json:"caret,omitempty"`
	Videos      []SemanticVideo `json:"videos"`
}

type SemanticBridgeConfig struct {
	CDPBaseURL        string
	PollInterval      time.Duration
	ReconnectInterval time.Duration
	ScreenWidth       int
	ScreenHeight      int
	AlwaysActive      bool
}

type SemanticBridgeStats struct {
	Connected              bool   `json:"connected"`
	TargetID               string `json:"target_id,omitempty"`
	TargetURL              string `json:"target_url,omitempty"`
	SmoothWheelsDispatched uint64 `json:"smooth_wheels_dispatched"`
	SmoothWheelFallbacks   uint64 `json:"smooth_wheel_fallbacks"`
	SemanticBroadcasts     uint64 `json:"semantic_broadcasts"`
	ErrorsSuppressed       uint64 `json:"errors_suppressed"`
	Subscribers            int    `json:"subscribers"`
}

type cdpTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

type cdpRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type cdpEnvelope struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *cdpError       `json:"error,omitempty"`
}

type cdpEvalEnvelope struct {
	Result struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	} `json:"result"`
	ExceptionDetails json.RawMessage `json:"exceptionDetails,omitempty"`
}

type cdpProbeScroll struct {
	X0            float64  `json:"x0"`
	Y0            float64  `json:"y0"`
	X1            float64  `json:"x1"`
	Y1            float64  `json:"y1"`
	ScrollTop     float64  `json:"scrollTop"`
	MaxScrollTop  float64  `json:"maxScrollTop"`
	ScrollLeft    float64  `json:"scrollLeft"`
	MaxScrollLeft float64  `json:"maxScrollLeft"`
	BgRgb         [3]uint8 `json:"bgRgb"`
}

type cdpProbeCaret struct {
	X          float64  `json:"x"`
	Y          float64  `json:"y"`
	H          float64  `json:"h"`
	FontSize   float64  `json:"fontSize"`
	FontFamily string   `json:"fontFamily"`
	FgRgb      [3]uint8 `json:"fgRgb"`
	BgRgb      [3]uint8 `json:"bgRgb"`
	IsPassword bool     `json:"isPassword"`
	BoxX0      float64  `json:"boxX0"`
	BoxY0      float64  `json:"boxY0"`
	BoxX1      float64  `json:"boxX1"`
	BoxY1      float64  `json:"boxY1"`
}

type cdpProbeVideo struct {
	X0      float64 `json:"x0"`
	Y0      float64 `json:"y0"`
	X1      float64 `json:"x1"`
	Y1      float64 `json:"y1"`
	Playing bool    `json:"playing"`
	VW      int     `json:"vw"`
	VH      int     `json:"vh"`
}

type cdpProbeResult struct {
	ScreenX         float64         `json:"screenX"`
	ScreenY         float64         `json:"screenY"`
	OuterW          float64         `json:"outerW"`
	OuterH          float64         `json:"outerH"`
	InnerW          float64         `json:"innerW"`
	InnerH          float64         `json:"innerH"`
	DPR             float64         `json:"dpr"`
	VisibilityState string          `json:"visibilityState"`
	HasFocus        bool            `json:"hasFocus"`
	Scroll          *cdpProbeScroll `json:"scroll"`
	Caret           *cdpProbeCaret  `json:"caret"`
	Videos          []cdpProbeVideo `json:"videos"`
}

type cdpSession struct {
	conn      *websocket.Conn
	target    cdpTarget
	writeMu   sync.Mutex
	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[int64]chan cdpEnvelope
	closed    atomic.Bool
	doneCh    chan struct{}
	closeOnce sync.Once
	onDetach  func()
}

func dialCDPSession(ctx context.Context, target cdpTarget, onDetach func()) (*cdpSession, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout: 1500 * time.Millisecond,
	}
	conn, _, err := dialer.DialContext(ctx, target.WebSocketDebuggerURL, nil)
	if err != nil {
		return nil, err
	}
	s := &cdpSession{
		conn:     conn,
		target:   target,
		pending:  make(map[int64]chan cdpEnvelope),
		doneCh:   make(chan struct{}),
		onDetach: onDetach,
	}
	go s.readLoop()
	return s, nil
}

func (s *cdpSession) readLoop() {
	defer func() {
		s.Close()
		if s.onDetach != nil {
			s.onDetach()
		}
	}()
	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		var env cdpEnvelope
		if json.Unmarshal(data, &env) != nil {
			continue
		}
		if env.ID > 0 {
			s.pendingMu.Lock()
			ch, ok := s.pending[env.ID]
			if ok {
				delete(s.pending, env.ID)
			}
			s.pendingMu.Unlock()
			if ok {
				select {
				case ch <- env:
				default:
				}
			}
			continue
		}
		if env.Method == "Inspector.detached" || env.Method == "Inspector.targetCrashed" {
			return
		}
	}
}

func (s *cdpSession) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if s == nil || s.closed.Load() {
		return nil, errors.New("cdp session closed")
	}
	id := s.nextID.Add(1)
	respCh := make(chan cdpEnvelope, 1)

	s.pendingMu.Lock()
	if s.closed.Load() {
		s.pendingMu.Unlock()
		return nil, errors.New("cdp session closed")
	}
	s.pending[id] = respCh
	s.pendingMu.Unlock()

	payload, err := json.Marshal(cdpRequest{ID: id, Method: method, Params: params})
	if err != nil {
		s.removePending(id)
		return nil, err
	}

	s.writeMu.Lock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	err = s.conn.WriteMessage(websocket.TextMessage, payload)
	s.writeMu.Unlock()
	if err != nil {
		s.removePending(id)
		s.Close()
		return nil, err
	}

	select {
	case env, ok := <-respCh:
		if !ok {
			return nil, errors.New("cdp session closed")
		}
		if env.Error != nil {
			return nil, fmt.Errorf("cdp %s error %d: %s", method, env.Error.Code, env.Error.Message)
		}
		return env.Result, nil
	case <-s.doneCh:
		s.removePending(id)
		return nil, errors.New("cdp session closed")
	case <-ctx.Done():
		s.removePending(id)
		return nil, ctx.Err()
	}
}

func (s *cdpSession) SendAsync(method string, params any) error {
	if s == nil || s.closed.Load() {
		return errors.New("cdp session closed")
	}
	id := s.nextID.Add(1)
	payload, err := json.Marshal(cdpRequest{ID: id, Method: method, Params: params})
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	if s.closed.Load() {
		s.writeMu.Unlock()
		return errors.New("cdp session closed")
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(150 * time.Millisecond))
	err = s.conn.WriteMessage(websocket.TextMessage, payload)
	s.writeMu.Unlock()
	if err != nil {
		s.Close()
		return err
	}
	return nil
}

func (s *cdpSession) removePending(id int64) {
	s.pendingMu.Lock()
	delete(s.pending, id)
	s.pendingMu.Unlock()
}

func (s *cdpSession) Alive() bool {
	return s != nil && !s.closed.Load()
}

func (s *cdpSession) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.doneCh)
		_ = s.conn.Close()
		s.pendingMu.Lock()
		for id, ch := range s.pending {
			close(ch)
			delete(s.pending, id)
		}
		s.pendingMu.Unlock()
	})
}

// SemanticBridge is the optional Chromium CDP smooth-wheel & semantic bridge for v8.
// Degrades silently to standard XTest wheel injection whenever Chromium CDP is absent.
type SemanticBridge struct {
	baseURL           string
	httpClient        *http.Client
	pollInterval      time.Duration
	reconnectInterval time.Duration
	alwaysActive      bool

	mu             sync.Mutex
	screenW        int
	screenH        int
	subs           map[TextSender]struct{}
	sess           *cdpSession
	seq            uint64
	lastMsg        SemanticMessage
	hasLastMsg     bool
	lastJSON       string
	lastDPR        float64
	vpX0           int
	vpY0           int
	vpX1           int
	vpY1           int
	hasViewport    bool
	ptrScreenX     float64
	ptrScreenY     float64
	hasPointer     bool
	lastTargetScan time.Time
	lastInputAt    time.Time

	smoothWheelsDispatched atomic.Uint64
	smoothWheelFallbacks   atomic.Uint64
	semanticBroadcasts     atomic.Uint64
	errorsSuppressed       atomic.Uint64

	wakeCh     chan struct{}
	refreshCh  chan struct{}
	stopCh     chan struct{}
	doneCh     chan struct{}
	rootCtx    context.Context
	rootCancel context.CancelFunc
	closeOnce  sync.Once
}

func NewDefaultSemanticBridge(screenW, screenH int) *SemanticBridge {
	return NewSemanticBridge(SemanticBridgeConfig{
		CDPBaseURL:   envOr("PULSE_CDP_URL", defaultCDPBaseURL),
		ScreenWidth:  screenW,
		ScreenHeight: screenH,
	})
}

func NewSemanticBridge(cfg SemanticBridgeConfig) *SemanticBridge {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.CDPBaseURL), "/")
	if baseURL == "" {
		baseURL = defaultCDPBaseURL
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = defaultSemanticPoll
	}
	recon := cfg.ReconnectInterval
	if recon <= 0 {
		recon = defaultSemanticReconnect
	}
	sw, sh := cfg.ScreenWidth, cfg.ScreenHeight
	if sw <= 0 {
		sw = 1920
	}
	if sh <= 0 {
		sh = 1080
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())
	b := &SemanticBridge{
		baseURL: baseURL,
		httpClient: &http.Client{
			Timeout: 1200 * time.Millisecond,
		},
		pollInterval:      poll,
		reconnectInterval: recon,
		alwaysActive:      cfg.AlwaysActive,
		screenW:           sw,
		screenH:           sh,
		subs:              make(map[TextSender]struct{}),
		lastDPR:           1.0,
		wakeCh:            make(chan struct{}, 1),
		refreshCh:         make(chan struct{}, 1),
		stopCh:            make(chan struct{}),
		doneCh:            make(chan struct{}),
		rootCtx:           rootCtx,
		rootCancel:        rootCancel,
	}

	go b.runLoop()
	if b.alwaysActive {
		b.signalWake()
	}
	return b
}

func (b *SemanticBridge) signalWake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *SemanticBridge) signalRefresh() {
	select {
	case b.refreshCh <- struct{}{}:
	default:
	}
}

func (b *SemanticBridge) SetScreenSize(w, h int) {
	if b == nil || w <= 0 || h <= 0 {
		return
	}
	b.mu.Lock()
	b.screenW = w
	b.screenH = h
	b.mu.Unlock()
}

func (b *SemanticBridge) Subscribe(s TextSender) {
	if b == nil || s == nil {
		return
	}
	b.mu.Lock()
	wasEmpty := len(b.subs) == 0
	b.subs[s] = struct{}{}
	cached := b.lastJSON
	active := b.hasLastMsg && b.lastMsg.Active
	b.mu.Unlock()

	if active && cached != "" {
		s.SendText(cached)
	}
	if wasEmpty {
		b.signalWake()
	}
}

func (b *SemanticBridge) Unsubscribe(s TextSender) {
	if b == nil || s == nil {
		return
	}
	b.mu.Lock()
	delete(b.subs, s)
	empty := len(b.subs) == 0 && !b.alwaysActive
	b.mu.Unlock()
	if empty {
		b.signalWake()
	}
}

func (b *SemanticBridge) shouldRun() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.alwaysActive || len(b.subs) > 0
}

func (b *SemanticBridge) UpdatePointerNorm(nx, ny float64) {
	if b == nil || math.IsNaN(nx) || math.IsInf(nx, 0) || math.IsNaN(ny) || math.IsInf(ny, 0) {
		return
	}
	b.mu.Lock()
	w, h := b.screenW, b.screenH
	nx = clampFloat(nx, 0, 1)
	ny = clampFloat(ny, 0, 1)
	b.ptrScreenX = nx * float64(max(1, w-1))
	b.ptrScreenY = ny * float64(max(1, h-1))
	b.hasPointer = true
	b.mu.Unlock()
}

func (b *SemanticBridge) NotifyInputActivity() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.lastInputAt = time.Now()
	b.mu.Unlock()
	b.signalRefresh()
}

func (b *SemanticBridge) Connected() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	s := b.sess
	b.mu.Unlock()
	return s.Alive()
}

func (b *SemanticBridge) Stats() SemanticBridgeStats {
	if b == nil {
		return SemanticBridgeStats{}
	}
	b.mu.Lock()
	subs := len(b.subs)
	connected := b.sess.Alive()
	var tid, turl string
	if connected {
		tid = b.sess.target.ID
		turl = b.sess.target.URL
	}
	b.mu.Unlock()
	return SemanticBridgeStats{
		Connected:              connected,
		TargetID:               tid,
		TargetURL:              turl,
		SmoothWheelsDispatched: b.smoothWheelsDispatched.Load(),
		SmoothWheelFallbacks:   b.smoothWheelFallbacks.Load(),
		SemanticBroadcasts:     b.semanticBroadcasts.Load(),
		ErrorsSuppressed:       b.errorsSuppressed.Load(),
		Subscribers:            subs,
	}
}

func (b *SemanticBridge) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.rootCancel()
		close(b.stopCh)
		b.disconnectSession(false)
		<-b.doneCh
	})
}

func (b *SemanticBridge) DispatchSmoothWheel(x, y, dxPx, dyPx float64) bool {
	if b == nil {
		return false
	}
	if math.IsNaN(x) || math.IsInf(x, 0) ||
		math.IsNaN(y) || math.IsInf(y, 0) ||
		math.IsNaN(dxPx) || math.IsInf(dxPx, 0) ||
		math.IsNaN(dyPx) || math.IsInf(dyPx, 0) ||
		(dxPx == 0 && dyPx == 0) {
		b.smoothWheelFallbacks.Add(1)
		return false
	}

	b.mu.Lock()
	sess := b.sess
	hasVP := b.hasViewport
	vpX0, vpY0, vpX1, vpY1 := b.vpX0, b.vpY0, b.vpX1, b.vpY1
	dpr := b.lastDPR
	if x < 0 || y < 0 {
		if b.hasPointer {
			x = b.ptrScreenX
			y = b.ptrScreenY
		} else if hasVP {
			x = float64(vpX0+vpX1) * 0.5
			y = float64(vpY0+vpY1) * 0.5
		}
	} else {
		b.ptrScreenX = x
		b.ptrScreenY = y
		b.hasPointer = true
	}
	b.mu.Unlock()

	if !sess.Alive() || !hasVP || vpX1 <= vpX0 || vpY1 <= vpY0 {
		b.smoothWheelFallbacks.Add(1)
		return false
	}
	if dpr <= 0 {
		dpr = 1.0
	}

	if x < float64(vpX0) || x >= float64(vpX1) || y < float64(vpY0) || y >= float64(vpY1) {
		b.smoothWheelFallbacks.Add(1)
		return false
	}

	vx := (x - float64(vpX0)) / dpr
	vy := (y - float64(vpY0)) / dpr
	dxPx = clampFloat(dxPx, -maxSmoothWheelDeltaPx, maxSmoothWheelDeltaPx)
	dyPx = clampFloat(dyPx, -maxSmoothWheelDeltaPx, maxSmoothWheelDeltaPx)

	params := map[string]any{
		"type":   "mouseWheel",
		"x":      vx,
		"y":      vy,
		"deltaX": dxPx,
		"deltaY": dyPx,
	}
	if err := sess.SendAsync("Input.dispatchMouseEvent", params); err != nil {
		b.errorsSuppressed.Add(1)
		b.disconnectSession(true)
		b.smoothWheelFallbacks.Add(1)
		return false
	}

	b.smoothWheelsDispatched.Add(1)
	b.NotifyInputActivity()
	return true
}

func (b *SemanticBridge) SmoothWheelHook() SmoothWheelHook {
	return func(hasPos bool, xPx, yPx int, dxPx, dyPx float64) bool {
		if !hasPos {
			return b.DispatchSmoothWheel(-1, -1, dxPx, dyPx)
		}
		return b.DispatchSmoothWheel(float64(xPx), float64(yPx), dxPx, dyPx)
	}
}

func (b *SemanticBridge) runLoop() {
	defer close(b.doneCh)
	backoff := b.reconnectInterval

	for {
		if !b.shouldRun() {
			b.disconnectSession(false)
			backoff = b.reconnectInterval
			select {
			case <-b.stopCh:
				return
			case <-b.wakeCh:
				continue
			}
		}

		if !b.Connected() {
			if err := b.connectOnce(); err != nil {
				b.errorsSuppressed.Add(1)
				wait := time.NewTimer(backoff)
				select {
				case <-b.stopCh:
					wait.Stop()
					return
				case <-b.wakeCh:
					wait.Stop()
					continue
				case <-wait.C:
				}
				backoff = min(backoff*2, maxSemanticReconnect)
				continue
			}
			backoff = b.reconnectInterval
		}

		if err := b.probeOnce(); err != nil {
			b.errorsSuppressed.Add(1)
			if !b.Connected() {
				continue
			}
		}

		if b.shouldRescanTarget() {
			b.maybeSwitchForegroundTarget()
		}

		sleepFor := b.currentPollInterval()
		timer := time.NewTimer(sleepFor)
		select {
		case <-b.stopCh:
			timer.Stop()
			return
		case <-b.wakeCh:
			timer.Stop()
		case <-b.refreshCh:
			timer.Stop()
			deb := time.NewTimer(semanticInputRefreshWait)
			select {
			case <-b.stopCh:
				deb.Stop()
				return
			case <-deb.C:
			}
		case <-timer.C:
		}
	}
}

func (b *SemanticBridge) currentPollInterval() time.Duration {
	b.mu.Lock()
	lastIn := b.lastInputAt
	b.mu.Unlock()
	if !lastIn.IsZero() && time.Since(lastIn) < 2*time.Second {
		return b.pollInterval
	}
	if b.pollInterval > defaultSemanticIdlePoll {
		return b.pollInterval
	}
	return defaultSemanticIdlePoll
}

func (b *SemanticBridge) shouldRescanTarget() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastTargetScan.IsZero() || time.Since(b.lastTargetScan) >= semanticTargetRescanGap
}

func (b *SemanticBridge) maybeSwitchForegroundTarget() {
	ctx, cancel := context.WithTimeout(b.rootCtx, 1000*time.Millisecond)
	defer cancel()
	target, err := b.discoverTarget(ctx)
	b.mu.Lock()
	b.lastTargetScan = time.Now()
	cur := b.sess
	b.mu.Unlock()
	if err != nil || cur == nil {
		return
	}
	if target.ID != "" && target.ID != cur.target.ID && target.WebSocketDebuggerURL != "" {
		b.disconnectSession(false)
		_ = b.connectTarget(ctx, target)
	}
}

func (b *SemanticBridge) connectOnce() error {
	ctx, cancel := context.WithTimeout(b.rootCtx, 1500*time.Millisecond)
	defer cancel()
	target, err := b.discoverTarget(ctx)
	if err != nil {
		return err
	}
	b.mu.Lock()
	b.lastTargetScan = time.Now()
	b.mu.Unlock()
	return b.connectTarget(ctx, target)
}

func (b *SemanticBridge) connectTarget(ctx context.Context, target cdpTarget) error {
	sess, err := dialCDPSession(ctx, target, func() {
		b.handleSessionClosed(target.ID)
	})
	if err != nil {
		return err
	}
	b.mu.Lock()
	old := b.sess
	b.sess = sess
	b.mu.Unlock()
	if old != nil {
		old.Close()
	}
	return nil
}

func (b *SemanticBridge) handleSessionClosed(targetID string) {
	select {
	case <-b.stopCh:
		return
	default:
	}
	b.mu.Lock()
	matched := b.sess != nil && b.sess.target.ID == targetID
	if matched {
		b.sess = nil
		b.hasViewport = false
	}
	wasActive := matched && b.hasLastMsg && b.lastMsg.Active
	b.mu.Unlock()
	if wasActive {
		b.emitInactive()
	}
	b.signalWake()
}

func (b *SemanticBridge) disconnectSession(broadcastInactive bool) {
	b.mu.Lock()
	old := b.sess
	b.sess = nil
	b.hasViewport = false
	wasActive := b.hasLastMsg && b.lastMsg.Active
	if !broadcastInactive {
		b.hasLastMsg = false
		b.lastJSON = ""
	}
	b.mu.Unlock()
	if old != nil {
		old.Close()
	}
	if broadcastInactive && wasActive {
		b.emitInactive()
	}
}

func (b *SemanticBridge) discoverTarget(ctx context.Context) (cdpTarget, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.baseURL+"/json", nil)
	if err != nil {
		return cdpTarget{}, err
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return cdpTarget{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return cdpTarget{}, fmt.Errorf("cdp /json status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return cdpTarget{}, err
	}
	var targets []cdpTarget
	if err := json.Unmarshal(body, &targets); err != nil {
		return cdpTarget{}, err
	}

	bestScore := -1
	var best cdpTarget
	for idx, t := range targets {
		if t.Type != "page" || strings.TrimSpace(t.WebSocketDebuggerURL) == "" {
			continue
		}
		lowerURL := strings.ToLower(t.URL)
		if strings.HasPrefix(lowerURL, "devtools://") || strings.HasPrefix(lowerURL, "chrome-extension://") {
			continue
		}
		score := 100 - min(idx, 50)
		if strings.HasPrefix(lowerURL, "http://") || strings.HasPrefix(lowerURL, "https://") || strings.HasPrefix(lowerURL, "file://") {
			score += 50
		}
		if score > bestScore {
			bestScore = score
			best = t
		}
	}
	if bestScore < 0 {
		return cdpTarget{}, errors.New("no eligible cdp page target")
	}
	best.WebSocketDebuggerURL = normalizeCDPWebSocketURL(b.baseURL, best.WebSocketDebuggerURL)
	return best, nil
}

func normalizeCDPWebSocketURL(baseURL, rawWS string) string {
	u, err := url.Parse(rawWS)
	if err != nil {
		return rawWS
	}
	if u.Host != "" {
		return rawWS
	}
	base, err := url.Parse(baseURL)
	if err != nil {
		return rawWS
	}
	scheme := "ws"
	if base.Scheme == "https" {
		scheme = "wss"
	}
	u.Scheme = scheme
	u.Host = base.Host
	return u.String()
}

func (b *SemanticBridge) probeOnce() error {
	b.mu.Lock()
	sess := b.sess
	hasPtr := b.hasPointer
	ptrX, ptrY := b.ptrScreenX, b.ptrScreenY
	hasVP := b.hasViewport
	vpX0, vpY0 := b.vpX0, b.vpY0
	dpr := b.lastDPR
	screenW, screenH := b.screenW, b.screenH
	b.mu.Unlock()

	if !sess.Alive() {
		return errors.New("not connected")
	}
	if dpr <= 0 {
		dpr = 1.0
	}
	ptrVx, ptrVy := -1.0, -1.0
	if hasPtr && hasVP {
		ptrVx = (ptrX - float64(vpX0)) / dpr
		ptrVy = (ptrY - float64(vpY0)) / dpr
	}

	ctx, cancel := context.WithTimeout(b.rootCtx, 900*time.Millisecond)
	defer cancel()

	rawRes, err := sess.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    buildSemanticProbeJS(ptrVx, ptrVy),
		"returnByValue": true,
		"silent":        true,
		"awaitPromise":  false,
	})
	if err != nil {
		if !sess.Alive() {
			b.disconnectSession(true)
		}
		return err
	}

	var evalEnv cdpEvalEnvelope
	if err := json.Unmarshal(rawRes, &evalEnv); err != nil {
		return err
	}
	if len(evalEnv.ExceptionDetails) > 0 || len(evalEnv.Result.Value) == 0 || string(evalEnv.Result.Value) == "null" {
		return nil
	}

	var probe cdpProbeResult
	if err := json.Unmarshal(evalEnv.Result.Value, &probe); err != nil {
		return err
	}

	if probe.VisibilityState == "hidden" {
		b.maybeSwitchForegroundTarget()
	}

	msg, nextDPR, nX0, nY0, nX1, nY1 := projectProbeToSemanticMessage(&probe, screenW, screenH)
	b.publishSemantic(msg, nextDPR, nX0, nY0, nX1, nY1)
	return nil
}

func (b *SemanticBridge) emitInactive() {
	msg := SemanticMessage{
		Type:        "semantic",
		Active:      false,
		SmoothWheel: false,
		Videos:      []SemanticVideo{},
	}
	b.publishSemantic(msg, 1.0, 0, 0, 0, 0)
}

func (b *SemanticBridge) publishSemantic(
	msg SemanticMessage,
	dpr float64,
	vpX0, vpY0, vpX1, vpY1 int,
) {
	if msg.Videos == nil {
		msg.Videos = []SemanticVideo{}
	}

	b.mu.Lock()
	if msg.Active && vpX1 > vpX0 && vpY1 > vpY0 {
		b.vpX0, b.vpY0, b.vpX1, b.vpY1 = vpX0, vpY0, vpX1, vpY1
		b.lastDPR = dpr
		b.hasViewport = true
	} else if !msg.Active {
		b.hasViewport = false
	}

	if b.hasLastMsg && semanticMessagesEqual(b.lastMsg, msg) {
		b.mu.Unlock()
		return
	}

	b.seq++
	msg.Seq = b.seq
	raw, err := json.Marshal(msg)
	if err != nil {
		b.mu.Unlock()
		return
	}
	payload := string(raw)
	b.lastMsg = cloneSemanticMessage(msg)
	b.hasLastMsg = true
	b.lastJSON = payload

	targets := make([]TextSender, 0, len(b.subs))
	for s := range b.subs {
		targets = append(targets, s)
	}
	b.mu.Unlock()

	b.semanticBroadcasts.Add(1)
	for _, s := range targets {
		s.SendText(payload)
	}
}

func projectProbeToSemanticMessage(
	probe *cdpProbeResult,
	screenW, screenH int,
) (SemanticMessage, float64, int, int, int, int) {
	dpr := probe.DPR
	if dpr < 0.5 || dpr > 4.0 || math.IsNaN(dpr) || math.IsInf(dpr, 0) {
		dpr = 1.0
	}

	chromeTopPx := int(math.Round(math.Max(0, probe.OuterH-probe.InnerH) * dpr))
	chromeLeftPx := int(math.Round(math.Max(0, (probe.OuterW-probe.InnerW)*0.5) * dpr))
	vpW := int(math.Round(math.Max(0, probe.InnerW) * dpr))
	vpH := int(math.Round(math.Max(0, probe.InnerH) * dpr))

	yOff := chromeTopPx
	vpX0 := int(math.Round(probe.ScreenX*dpr)) + chromeLeftPx
	vpY0 := int(math.Round(probe.ScreenY*dpr)) + chromeTopPx
	vpX1 := vpX0 + vpW
	vpY1 := vpY0 + vpH

	clampedVPX0 := clampInt(vpX0, 0, screenW)
	clampedVPY0 := clampInt(vpY0, 0, screenH)
	clampedVPX1 := clampInt(vpX1, clampedVPX0, screenW)
	clampedVPY1 := clampInt(vpY1, clampedVPY0, screenH)

	msg := SemanticMessage{
		Type:        "semantic",
		Active:      true,
		SmoothWheel: clampedVPX1 > clampedVPX0 && clampedVPY1 > clampedVPY0,
		DPR:         math.Round(dpr*100) / 100,
		ViewportX0:  clampedVPX0,
		ViewportY0:  clampedVPY0,
		ViewportX1:  clampedVPX1,
		ViewportY1:  clampedVPY1,
		Videos:      make([]SemanticVideo, 0, min(len(probe.Videos), maxSemanticVideos)),
	}

	if probe.Scroll != nil {
		sx0 := clampInt(vpX0+int(math.Round(probe.Scroll.X0*dpr)), clampedVPX0, clampedVPX1)
		sy0 := clampInt(vpY0+int(math.Round(probe.Scroll.Y0*dpr)), clampedVPY0, clampedVPY1)
		sx1 := clampInt(vpX0+int(math.Round(probe.Scroll.X1*dpr)), sx0, clampedVPX1)
		sy1 := clampInt(vpY0+int(math.Round(probe.Scroll.Y1*dpr)), sy0, clampedVPY1)
		if sx1 > sx0 && sy1 > sy0 {
			maxTop := math.Max(0, sanitizeFinite(probe.Scroll.MaxScrollTop, 0))
			scrollTop := clampFloat(sanitizeFinite(probe.Scroll.ScrollTop, 0), 0, maxTop)
			maxLeft := math.Max(0, sanitizeFinite(probe.Scroll.MaxScrollLeft, 0))
			scrollLeft := clampFloat(sanitizeFinite(probe.Scroll.ScrollLeft, 0), 0, maxLeft)
			msg.Scroll = &SemanticScroll{
				X0:            sx0,
				Y0:            sy0,
				X1:            sx1,
				Y1:            sy1,
				ScrollTop:     math.Round(scrollTop*10) / 10,
				MaxScrollTop:  math.Round(maxTop*10) / 10,
				ScrollLeft:    math.Round(scrollLeft*10) / 10,
				MaxScrollLeft: math.Round(maxLeft*10) / 10,
				BgRgb:         probe.Scroll.BgRgb,
				YOff:          yOff,
				CanScrollUp:   scrollTop > 0.5,
				CanScrollDown: (maxTop - scrollTop) > 0.5,
			}
		}
	}

	if probe.Caret != nil {
		if probe.Caret.IsPassword {
			msg.Caret = &SemanticCaret{IsPassword: true}
		} else {
			ch := int(math.Round(sanitizeFinite(probe.Caret.H, 0) * dpr))
			if ch >= 6 && ch <= 240 {
				cx := clampInt(vpX0+int(math.Round(sanitizeFinite(probe.Caret.X, 0)*dpr)), clampedVPX0, clampedVPX1)
				cy := clampInt(vpY0+int(math.Round(sanitizeFinite(probe.Caret.Y, 0)*dpr)), clampedVPY0, clampedVPY1)
				fs := clampFloat(sanitizeFinite(probe.Caret.FontSize, 14)*dpr, 8, 96)
				bx0 := clampInt(vpX0+int(math.Round(sanitizeFinite(probe.Caret.BoxX0, 0)*dpr)), clampedVPX0, clampedVPX1)
				by0 := clampInt(vpY0+int(math.Round(sanitizeFinite(probe.Caret.BoxY0, 0)*dpr)), clampedVPY0, clampedVPY1)
				bx1 := clampInt(vpX0+int(math.Round(sanitizeFinite(probe.Caret.BoxX1, 0)*dpr)), bx0, clampedVPX1)
				by1 := clampInt(vpY0+int(math.Round(sanitizeFinite(probe.Caret.BoxY1, 0)*dpr)), by0, clampedVPY1)
				msg.Caret = &SemanticCaret{
					X:          cx,
					Y:          cy,
					H:          ch,
					FontSize:   math.Round(fs*10) / 10,
					FontFamily: trimUTF8(probe.Caret.FontFamily, maxSemanticFontFamilyLen),
					FgRgb:      probe.Caret.FgRgb,
					BgRgb:      probe.Caret.BgRgb,
					IsPassword: false,
					BoxX0:      bx0,
					BoxY0:      by0,
					BoxX1:      bx1,
					BoxY1:      by1,
				}
			}
		}
	}

	for _, v := range probe.Videos {
		if len(msg.Videos) >= maxSemanticVideos {
			break
		}
		vx0 := clampInt(vpX0+int(math.Round(sanitizeFinite(v.X0, 0)*dpr)), clampedVPX0, clampedVPX1)
		vy0 := clampInt(vpY0+int(math.Round(sanitizeFinite(v.Y0, 0)*dpr)), clampedVPY0, clampedVPY1)
		vx1 := clampInt(vpX0+int(math.Round(sanitizeFinite(v.X1, 0)*dpr)), vx0, clampedVPX1)
		vy1 := clampInt(vpY0+int(math.Round(sanitizeFinite(v.Y1, 0)*dpr)), vy0, clampedVPY1)
		if vx1-vx0 < 16 || vy1-vy0 < 16 {
			continue
		}
		msg.Videos = append(msg.Videos, SemanticVideo{
			X0:      vx0,
			Y0:      vy0,
			X1:      vx1,
			Y1:      vy1,
			Playing: v.Playing,
			VW:      max(0, v.VW),
			VH:      max(0, v.VH),
		})
	}

	return msg, dpr, clampedVPX0, clampedVPY0, clampedVPX1, clampedVPY1
}

func semanticMessagesEqual(a, b SemanticMessage) bool {
	if a.Active != b.Active ||
		a.SmoothWheel != b.SmoothWheel ||
		a.DPR != b.DPR ||
		a.ViewportX0 != b.ViewportX0 ||
		a.ViewportY0 != b.ViewportY0 ||
		a.ViewportX1 != b.ViewportX1 ||
		a.ViewportY1 != b.ViewportY1 {
		return false
	}
	if (a.Scroll == nil) != (b.Scroll == nil) {
		return false
	}
	if a.Scroll != nil && b.Scroll != nil {
		as, bs := a.Scroll, b.Scroll
		if as.X0 != bs.X0 || as.Y0 != bs.Y0 || as.X1 != bs.X1 || as.Y1 != bs.Y1 ||
			as.BgRgb != bs.BgRgb || as.YOff != bs.YOff ||
			as.CanScrollUp != bs.CanScrollUp || as.CanScrollDown != bs.CanScrollDown ||
			math.Abs(as.ScrollTop-bs.ScrollTop) >= 1.0 ||
			math.Abs(as.MaxScrollTop-bs.MaxScrollTop) >= 1.0 ||
			math.Abs(as.ScrollLeft-bs.ScrollLeft) >= 1.0 ||
			math.Abs(as.MaxScrollLeft-bs.MaxScrollLeft) >= 1.0 {
			return false
		}
	}
	if (a.Caret == nil) != (b.Caret == nil) {
		return false
	}
	if a.Caret != nil && b.Caret != nil && *a.Caret != *b.Caret {
		return false
	}
	if len(a.Videos) != len(b.Videos) {
		return false
	}
	for i := range a.Videos {
		if a.Videos[i] != b.Videos[i] {
			return false
		}
	}
	return true
}

func cloneSemanticMessage(m SemanticMessage) SemanticMessage {
	out := m
	if m.Scroll != nil {
		sc := *m.Scroll
		out.Scroll = &sc
	}
	if m.Caret != nil {
		ct := *m.Caret
		out.Caret = &ct
	}
	out.Videos = make([]SemanticVideo, len(m.Videos))
	copy(out.Videos, m.Videos)
	return out
}

func sanitizeFinite(v, fallback float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	return v
}

func trimUTF8(raw string, maxBytes int) string {
	s := strings.TrimSpace(strings.TrimRight(raw, "\x00"))
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func buildSemanticProbeJS(ptrVx, ptrVy float64) string {
	return fmt.Sprintf(`(function(px, py){
  try {
    var iw = window.innerWidth || document.documentElement.clientWidth || 0;
    var ih = window.innerHeight || document.documentElement.clientHeight || 0;
    if (iw <= 0 || ih <= 0) return null;

    function parseRgb(str) {
      if (!str || str === 'transparent') return null;
      var m = str.match(/rgba?\(\s*([\d.]+)[\s,]+([\d.]+)[\s,]+([\d.]+)(?:[\s,/]+([\d.]+))?\s*\)/i);
      if (!m) return null;
      var a = m[4] === undefined ? 1 : parseFloat(m[4]);
      if (!(a > 0.1)) return null;
      return [
        Math.max(0, Math.min(255, Math.round(parseFloat(m[1])))),
        Math.max(0, Math.min(255, Math.round(parseFloat(m[2])))),
        Math.max(0, Math.min(255, Math.round(parseFloat(m[3]))))
      ];
    }

    function resolveOpaqueBg(el) {
      var cur = el;
      for (var d = 0; cur && d < 12; d++, cur = cur.parentElement) {
        var rgb = parseRgb(getComputedStyle(cur).backgroundColor);
        if (rgb) return rgb;
      }
      var bodyBg = document.body && parseRgb(getComputedStyle(document.body).backgroundColor);
      if (bodyBg) return bodyBg;
      var docBg = document.documentElement && parseRgb(getComputedStyle(document.documentElement).backgroundColor);
      if (docBg) return docBg;
      return [255, 255, 255];
    }

    function isScrollable(el) {
      if (!el || el.nodeType !== 1) return false;
      var cs = getComputedStyle(el);
      var oy = cs.overflowY, ox = cs.overflowX;
      var canY = (oy === 'auto' || oy === 'scroll' || oy === 'overlay') && (el.scrollHeight > el.clientHeight + 2);
      var canX = (ox === 'auto' || ox === 'scroll' || ox === 'overlay') && (el.scrollWidth > el.clientWidth + 2);
      if (!canY && !canX) return false;
      var r = el.getBoundingClientRect();
      return r.width >= 80 && r.height >= 80;
    }

    var docScroll = document.scrollingElement || document.documentElement || document.body;
    var scrollEl = null;
    if (px >= 0 && py >= 0 && px < iw && py < ih && document.elementFromPoint) {
      var hit = document.elementFromPoint(px, py);
      for (var cur = hit, d = 0; cur && cur !== document.documentElement && cur !== document.body && d < 24; d++, cur = cur.parentElement) {
        if (isScrollable(cur)) { scrollEl = cur; break; }
      }
    }
    if (!scrollEl) scrollEl = docScroll;

    var isDoc = (scrollEl === docScroll || scrollEl === document.documentElement || scrollEl === document.body);
    var sRect = isDoc ? { left: 0, top: 0, right: iw, bottom: ih, width: iw, height: ih } : scrollEl.getBoundingClientRect();
    var sx0 = Math.max(0, sRect.left), sy0 = Math.max(0, sRect.top);
    var sx1 = Math.min(iw, sRect.right), sy1 = Math.min(ih, sRect.bottom);
    var sw = sx1 - sx0, sh = sy1 - sy0;

    var stickyTop = 0, stickyBot = 0;
    if (sw >= 120 && sh >= 120 && document.elementFromPoint) {
      var xs = [sx0 + sw * 0.25, sx0 + sw * 0.5, sx0 + sw * 0.75];
      var topYs = [sy0 + 8, sy0 + 28];
      for (var ti = 0; ti < topYs.length; ti++) {
        for (var xi = 0; xi < xs.length; xi++) {
          var el = document.elementFromPoint(xs[xi], topYs[ti]);
          for (var c = el, depth = 0; c && c !== scrollEl && c !== document.body && depth < 6; depth++, c = c.parentElement) {
            var pos = getComputedStyle(c).position;
            if (pos === 'fixed' || pos === 'sticky') {
              var rr = c.getBoundingClientRect();
              if (rr.width >= sw * 0.45 && rr.top <= sy0 + 8 && rr.bottom > sy0 && rr.bottom < sy0 + sh * 0.35) {
                var ins = rr.bottom - sy0;
                if (ins > stickyTop) stickyTop = ins;
              }
              break;
            }
          }
        }
      }
      var botY = sy1 - 10;
      for (var bi = 0; bi < xs.length; bi++) {
        var bel = document.elementFromPoint(xs[bi], botY);
        for (var bc = bel, bd = 0; bc && bc !== scrollEl && bc !== document.body && bd < 6; bd++, bc = bc.parentElement) {
          var bpos = getComputedStyle(bc).position;
          if (bpos === 'fixed' || bpos === 'sticky') {
            var br = bc.getBoundingClientRect();
            if (br.width >= sw * 0.45 && br.bottom >= sy1 - 8 && br.top < sy1 && br.height < sh * 0.25) {
              var bins = sy1 - br.top;
              if (bins > stickyBot) stickyBot = bins;
            }
            break;
          }
        }
      }
    }

    var scrollObj = {
      x0: sx0,
      y0: Math.min(sy1, sy0 + stickyTop),
      x1: sx1,
      y1: Math.max(sy0 + stickyTop, sy1 - stickyBot),
      scrollTop: isDoc ? (window.scrollY || (docScroll ? docScroll.scrollTop : 0) || 0) : (scrollEl.scrollTop || 0),
      maxScrollTop: isDoc ? Math.max(0, (docScroll ? docScroll.scrollHeight : 0) - ih) : Math.max(0, (scrollEl.scrollHeight || 0) - (scrollEl.clientHeight || 0)),
      scrollLeft: isDoc ? (window.scrollX || (docScroll ? docScroll.scrollLeft : 0) || 0) : (scrollEl.scrollLeft || 0),
      maxScrollLeft: isDoc ? Math.max(0, (docScroll ? docScroll.scrollWidth : 0) - iw) : Math.max(0, (scrollEl.scrollWidth || 0) - (scrollEl.clientWidth || 0)),
      bgRgb: resolveOpaqueBg(scrollEl)
    };

    var caretObj = null;
    var ae = document.activeElement;
    while (ae && ae.shadowRoot && ae.shadowRoot.activeElement) {
      ae = ae.shadowRoot.activeElement;
    }
    if (ae && ae !== document.body && ae !== document.documentElement) {
      var tag = (ae.tagName || '').toUpperCase();
      var nonTextTypes = { button:1, submit:1, reset:1, checkbox:1, radio:1, range:1, color:1, file:1, hidden:1, image:1 };
      var inputType = tag === 'INPUT' ? ((ae.type || 'text').toLowerCase()) : '';
      var isEditable = (tag === 'TEXTAREA') || (tag === 'INPUT' && !nonTextTypes[inputType]) || Boolean(ae.isContentEditable);
      if (isEditable && !ae.readOnly && !ae.disabled) {
        var cs = getComputedStyle(ae);
        var ac = ((ae.getAttribute && ae.getAttribute('autocomplete')) || '').toLowerCase();
        var sec = (cs.webkitTextSecurity || '').toLowerCase();
        var isPwd = (inputType === 'password') ||
          (sec && sec !== 'none') ||
          /(current-password|new-password|one-time-code|cc-number|cc-csc)/.test(ac);
        if (isPwd) {
          caretObj = { isPassword: true };
        } else {
          var ar = ae.getBoundingClientRect();
          if (ar.width > 4 && ar.height > 4 && ar.bottom > 0 && ar.top < ih && ar.right > 0 && ar.left < iw) {
            var fontSize = parseFloat(cs.fontSize) || 14;
            var lineH = parseFloat(cs.lineHeight);
            if (!(lineH > 0)) lineH = Math.round(fontSize * 1.25);
            var fgRgb = parseRgb(cs.color) || [0, 0, 0];
            var bgRgb = resolveOpaqueBg(ae);
            var cx = ar.left, cy = ar.top, ch = Math.min(ar.height, lineH);
            var ok = false;

            if (ae.isContentEditable) {
              var sel = window.getSelection && window.getSelection();
              if (sel && sel.rangeCount > 0 && sel.isCollapsed) {
                var rng = sel.getRangeAt(0).cloneRange();
                var rects = rng.getClientRects();
                if (rects && rects.length > 0) {
                  cx = rects[0].left;
                  cy = rects[0].top;
                  ch = rects[0].height > 4 ? rects[0].height : lineH;
                  ok = true;
                } else {
                  cx = ar.left + (parseFloat(cs.paddingLeft) || 0);
                  cy = ar.top + (parseFloat(cs.paddingTop) || 0);
                  ok = true;
                }
              }
            } else {
              var pos = typeof ae.selectionStart === 'number' ? ae.selectionStart : (ae.value ? ae.value.length : 0);
              var end = typeof ae.selectionEnd === 'number' ? ae.selectionEnd : pos;
              if (pos === end) {
                var before = (ae.value || '').slice(0, pos);
                var padL2 = (parseFloat(cs.paddingLeft) || 0) + (parseFloat(cs.borderLeftWidth) || 0);
                var padT2 = (parseFloat(cs.paddingTop) || 0) + (parseFloat(cs.borderTopWidth) || 0);
                if (!window.__pulseMeasureCtx) {
                  var mc = document.createElement('canvas');
                  window.__pulseMeasureCtx = mc.getContext('2d');
                }
                var mctx = window.__pulseMeasureCtx;
                var lineTxt = before;
                var rowIdx = 0;
                if (tag === 'TEXTAREA') {
                  var parts = before.split('\n');
                  rowIdx = parts.length - 1;
                  lineTxt = parts[rowIdx];
                }
                var tw = 0;
                if (mctx && lineTxt.length > 0) {
                  mctx.font = cs.font || (fontSize + 'px ' + (cs.fontFamily || 'sans-serif'));
                  tw = mctx.measureText(lineTxt).width || 0;
                }
                cx = ar.left + padL2 + tw - (ae.scrollLeft || 0);
                if (tag === 'TEXTAREA') {
                  cy = ar.top + padT2 + rowIdx * lineH - (ae.scrollTop || 0);
                } else {
                  cy = ar.top + Math.max(0, (ar.height - ch) * 0.5);
                }
                cx = Math.max(ar.left, Math.min(ar.right, cx));
                cy = Math.max(ar.top, Math.min(ar.bottom - ch, cy));
                ok = true;
              }
            }
            if (ok) {
              caretObj = {
                x: cx,
                y: cy,
                h: ch,
                fontSize: fontSize,
                fontFamily: cs.fontFamily || 'sans-serif',
                fgRgb: fgRgb,
                bgRgb: bgRgb,
                isPassword: false,
                boxX0: Math.max(0, ar.left),
                boxY0: Math.max(0, ar.top),
                boxX1: Math.min(iw, ar.right),
                boxY1: Math.min(ih, ar.bottom)
              };
            }
          }
        }
      }
    }

    var videos = [];
    var vids = document.querySelectorAll('video');
    for (var vi = 0; vi < vids.length && videos.length < 8; vi++) {
      var v = vids[vi];
      var vr = v.getBoundingClientRect();
      if (vr.width < 32 || vr.height < 32 || vr.bottom <= 0 || vr.right <= 0 || vr.top >= ih || vr.left >= iw) continue;
      var vcs = getComputedStyle(v);
      if (vcs.display === 'none' || vcs.visibility === 'hidden' || parseFloat(vcs.opacity) === 0) continue;
      videos.push({
        x0: Math.max(0, vr.left),
        y0: Math.max(0, vr.top),
        x1: Math.min(iw, vr.right),
        y1: Math.min(ih, vr.bottom),
        playing: !v.paused && !v.ended && v.readyState >= 2,
        vw: v.videoWidth || 0,
        vh: v.videoHeight || 0
      });
    }

    return {
      screenX: window.screenX || window.screenLeft || 0,
      screenY: window.screenY || window.screenTop || 0,
      outerW: window.outerWidth || iw,
      outerH: window.outerHeight || ih,
      innerW: iw,
      innerH: ih,
      dpr: window.devicePixelRatio || 1,
      visibilityState: document.visibilityState || 'visible',
      hasFocus: typeof document.hasFocus === 'function' ? document.hasFocus() : true,
      scroll: scrollObj,
      caret: caretObj,
      videos: videos
    };
  } catch (_) {
    return null;
  }
})(%.2f, %.2f)`, ptrVx, ptrVy)
}
