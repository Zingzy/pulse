package main

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type recordedInputEvent struct {
	kind   string
	nx     float64
	ny     float64
	button byte
	down   bool
	dx     float64
	dy     float64
	hasPos bool
	keysym uint32
	text   string
}

type recordingInputInjector struct {
	mu     sync.Mutex
	events []recordedInputEvent
}

func (r *recordingInputInjector) record(ev recordedInputEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *recordingInputInjector) snapshot() []recordedInputEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedInputEvent, len(r.events))
	copy(out, r.events)
	return out
}

func (r *recordingInputInjector) Move(nx, ny float64) {
	r.record(recordedInputEvent{kind: "move", nx: nx, ny: ny})
}

func (r *recordingInputInjector) Button(button byte, down bool, nx, ny float64) {
	r.record(recordedInputEvent{kind: "button", button: button, down: down, nx: nx, ny: ny})
}

func (r *recordingInputInjector) Wheel(dx, dy int) {
	r.record(recordedInputEvent{kind: "wheel", dx: float64(dx), dy: float64(dy)})
}

func (r *recordingInputInjector) WheelPixels(hasPos bool, nx, ny, dx, dy float64) {
	r.record(recordedInputEvent{kind: "wheel_pixels", hasPos: hasPos, nx: nx, ny: ny, dx: dx, dy: dy})
}

func (r *recordingInputInjector) Key(keysym uint32, down bool) {
	r.record(recordedInputEvent{kind: "key", keysym: keysym, down: down})
}

func (r *recordingInputInjector) Paste(text string) {
	r.record(recordedInputEvent{kind: "paste", text: text})
}

func (r *recordingInputInjector) ReleaseAll() {
	r.record(recordedInputEvent{kind: "release"})
}

func (r *recordingInputInjector) Close() {}

func TestScaleNormalizedPointAndRetinaMultiMonitorBounds(t *testing.T) {
	// Standard Retina logical display (1512x982 points for 3024x1964 backing pixels).
	b := DisplayBounds{OriginX: 0, OriginY: 0, Width: 1512, Height: 982}
	x, y := ScaleNormalizedPoint(0.5, 0.25, b)
	if math.Abs(x-756.0) > 1e-6 || math.Abs(y-245.5) > 1e-6 {
		t.Fatalf("center scale got (%.3f, %.3f), want (756, 245.5)", x, y)
	}

	// Out-of-bounds and NaN/Inf clamping.
	x, y = ScaleNormalizedPoint(-0.5, 2.5, b)
	if x != 0 || y != 982 {
		t.Fatalf("out-of-bounds clamp got (%.1f, %.1f), want (0, 982)", x, y)
	}
	x, y = ScaleNormalizedPoint(math.NaN(), math.Inf(1), b)
	if x != 0 || y != 0 {
		t.Fatalf("NaN/Inf clamp got (%.1f, %.1f), want (0, 0)", x, y)
	}

	// Secondary monitor offset origin.
	sec := DisplayBounds{OriginX: 1920, OriginY: -200, Width: 2560, Height: 1440}
	x, y = ScaleNormalizedPoint(0.5, 0.5, sec)
	if math.Abs(x-3200.0) > 1e-6 || math.Abs(y-520.0) > 1e-6 {
		t.Fatalf("offset display got (%.3f, %.3f), want (3200, 520)", x, y)
	}
}

func TestSmoothPixelScrollClampingAndSign(t *testing.T) {
	// Browser positive dy (scroll down) maps to negative macOS pixel wheel delta.
	wx, wy := ClampScrollPixels(12.4, 48.6)
	if wx != -12 || wy != -49 {
		t.Fatalf("ClampScrollPixels(12.4, 48.6) = (%d, %d), want (-12, -49)", wx, wy)
	}

	// Extreme burst deltas clamp to [-500, 500].
	wx, wy = ClampScrollPixels(-9999, 9999)
	if wx != 500 || wy != -500 {
		t.Fatalf("ClampScrollPixels(-9999, 9999) = (%d, %d), want (500, -500)", wx, wy)
	}

	// NaN/Inf produce 0.
	wx, wy = ClampScrollPixels(math.NaN(), math.Inf(-1))
	if wx != 0 || wy != 0 {
		t.Fatalf("ClampScrollPixels(NaN, -Inf) = (%d, %d), want (0, 0)", wx, wy)
	}
}

func TestButtonDragAndKeysymMapping(t *testing.T) {
	kind, bit := MapButtonEvent(1, true)
	if kind != MacMouseLeftDown || bit != 1 {
		t.Fatalf("left down: got (%d, %d)", kind, bit)
	}
	if MapMoveEvent(bit) != MacMouseLeftDrag {
		t.Fatalf("expected MacMouseLeftDrag while left button held")
	}

	kind, bit = MapButtonEvent(3, true)
	if kind != MacMouseRightDown || bit != 4 {
		t.Fatalf("right down: got (%d, %d)", kind, bit)
	}
	if MapMoveEvent(bit) != MacMouseRightDrag {
		t.Fatalf("expected MacMouseRightDrag while right button held")
	}

	kind, bit = MapButtonEvent(2, false)
	if kind != MacMouseCenterUp || bit != 2 {
		t.Fatalf("middle up: got (%d, %d)", kind, bit)
	}
	if MapMoveEvent(0) != MacMouseMove {
		t.Fatalf("expected MacMouseMove with no button held")
	}

	// Keysym -> macOS virtual keycode & modifiers.
	cases := []struct {
		ks      uint32
		wantVK  int
		wantMod bool
		modMask MacModifierMask
		uni     rune
	}{
		{0xff0d, 0x24, false, 0, 0},             // Return
		{0xff08, 0x33, false, 0, 0},             // Backspace
		{0xff1b, 0x35, false, 0, 0},             // Escape
		{0xff51, 0x7B, false, 0, 0},             // ArrowLeft
		{0xffe1, 0x38, true, MacModShift, 0},    // Shift_L
		{0xffeb, 0x37, true, MacModCommand, 0},  // Meta_L -> Command
		{'a', 0x00, false, 0, 0},                // 'a'
		{' ', 0x31, false, 0, 0},                // Space
		{0x010000e9, -1, false, 0, rune(0x00e9)}, // Unicode 'é'
	}
	for _, tc := range cases {
		m := MapX11KeysymToMac(tc.ks)
		if m.KeyCode != tc.wantVK || m.IsModifier != tc.wantMod || m.ModBit != tc.modMask || m.UnicodeRune != tc.uni {
			t.Fatalf("MapX11KeysymToMac(0x%x) = %+v, want vk=0x%x mod=%v mask=0x%x uni=%q",
				tc.ks, m, tc.wantVK, tc.wantMod, tc.modMask, tc.uni)
		}
	}
}

func TestBinaryInput0x02To0x05RoundTripAndAllowInputGuard(t *testing.T) {
	// 0x02 mouse move
	mv := EncodeBinaryMouseMove(0.25, 0.75)
	ev, ok := ParseBinaryInputMessage(mv)
	if !ok || ev.Type != "m" || math.Abs(ev.X-0.25) > 1e-4 || math.Abs(ev.Y-0.75) > 1e-4 {
		t.Fatalf("0x02 move decode mismatch: ok=%v ev=%+v", ok, ev)
	}

	// 0x03 mouse button
	btn := EncodeBinaryMouseButton(3, true, 0.5, 0.5)
	ev, ok = ParseBinaryInputMessage(btn)
	if !ok || ev.Type != "b" || ev.Button != 3 || !ev.Down || math.Abs(ev.X-0.5) > 1e-4 {
		t.Fatalf("0x03 button decode mismatch: ok=%v ev=%+v", ok, ev)
	}

	// 0x04 smooth pixel scroll
	scr := EncodeBinaryScroll(true, false, 0.4, 0.6, -15, 120)
	ev, ok = ParseBinaryInputMessage(scr)
	if !ok || ev.Type != "wp" || ev.DX != -15 || ev.DY != 120 || math.Abs(ev.X-0.4) > 1e-4 {
		t.Fatalf("0x04 pixel scroll decode mismatch: ok=%v ev=%+v", ok, ev)
	}

	// 0x05 key down
	key := EncodeBinaryKey(0xff0d, true)
	ev, ok = ParseBinaryInputMessage(key)
	if !ok || ev.Type != "k" || !ev.Down || ev.Keysym != 0xff0d {
		t.Fatalf("0x05 key decode mismatch: ok=%v ev=%+v", ok, ev)
	}

	// Verify GuardedInputInjector(allow=false) NEVER forwards events to inner injector.
	rec := &recordingInputInjector{}
	blocked := NewGuardedInputInjector(false, rec)
	blocked.Move(0.5, 0.5)
	blocked.Button(1, true, 0.5, 0.5)
	blocked.WheelPixels(true, 0.5, 0.5, 0, 120)
	blocked.Key(0xff0d, true)
	blocked.Paste("hello")
	blocked.ReleaseAll()
	if got := len(rec.snapshot()); got != 0 {
		t.Fatalf("allowInput=false leaked %d events to inner injector", got)
	}

	// Verify NewPlatformInputInjector(false) returns NoopInputInjector (never touches OS HID).
	if _, isNoop := NewPlatformInputInjector(false).(*NoopInputInjector); !isNoop {
		t.Fatalf("expected NoopInputInjector when allowInput=false")
	}
}

func TestWebSocketDispatchesBinary0x02To0x05AndJSONInputToRecordingInjector(t *testing.T) {
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:      1280,
		Height:     720,
		FPS:        60,
		Codec:      CodecTypeH264,
		AllowInput: true,
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	rec := &recordingInputInjector{}
	srv := httptest.NewServer(NewHTTPMux(b, NewGuardedInputInjector(true, rec)))
	defer srv.Close()

	// Verify embedded standalone web UI is mounted on /.
	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("/ws dial failed: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, rawHello, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read hello failed: %v", err)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		t.Fatalf("hello json failed: %v", err)
	}
	if !hello.AllowInput {
		t.Fatalf("expected hello.AllowInput=true")
	}

	// Send binary 0x02/0x03/0x04/0x05 + JSON wp/k events (all caught by recordingInputInjector, ZERO OS clicks!).
	if err := conn.WriteMessage(websocket.BinaryMessage, EncodeBinaryMouseMove(0.2, 0.3)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, EncodeBinaryMouseButton(1, true, 0.2, 0.3)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, EncodeBinaryScroll(true, false, 0.2, 0.3, 0, 80)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, EncodeBinaryKey('x', true)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteJSON(map[string]any{"t": "k", "ks": uint32('x'), "d": false}); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(rec.snapshot()) >= 6 { // 4 binary + 1 json + 1 disconnect release
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	evs := rec.snapshot()
	if len(evs) < 5 {
		t.Fatalf("expected >= 5 recorded input events, got %d (%+v)", len(evs), evs)
	}
	if evs[0].kind != "move" || evs[1].kind != "button" || evs[2].kind != "wheel_pixels" || evs[3].kind != "key" || evs[4].kind != "key" {
		t.Fatalf("unexpected input event sequence: %+v", evs)
	}
}

func TestBarcodePayloadEncodeDecodeRoundTrip(t *testing.T) {
	frameIdx := uint64(123456)
	wallUs := uint64(1766789123456789)
	raw := EncodeBarcodePayload(frameIdx, wallUs)
	gotIdx, gotMs, gotSub, ok := DecodeBarcodePayload(raw)
	if !ok {
		t.Fatalf("DecodeBarcodePayload failed on valid payload")
	}
	if gotIdx != uint32(frameIdx) {
		t.Fatalf("frameIdx = %d, want %d", gotIdx, frameIdx)
	}
	if gotMs != uint32(wallUs/1000) {
		t.Fatalf("wallMs = %d, want %d", gotMs, uint32(wallUs/1000))
	}
	if gotSub != uint8((wallUs%1000)/4) {
		t.Fatalf("subMs4Us = %d, want %d", gotSub, uint8((wallUs%1000)/4))
	}

	// Corrupt one bit -> checksum must fail.
	bad := raw
	bad[4] ^= 0x01
	if _, _, _, ok := DecodeBarcodePayload(bad); ok {
		t.Fatalf("expected checksum failure on corrupted barcode payload")
	}
}
