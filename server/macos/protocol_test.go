package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWireV8HeaderRoundTripAndByteLayout(t *testing.T) {
	payload := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x28, 0xaa, 0xbb}
	hdr := V8FrameHeader{
		Magic:       WireMagicV8,
		Flags:       FlagV8IsKey,
		Width:       1920,
		Height:      1080,
		Epoch:       7,
		FrameID:     42,
		ServerPtsUs: 0x0102030405060708,
		GrabConvUs:  915,
		EncUs:       1280,
		CRFQ4:       EncodeCRFQ4(18.5),
	}

	pkt := EncodeV8Frame(hdr, payload)
	if len(pkt) != WireHeaderLenV8+len(payload) {
		t.Fatalf("expected packet length %d, got %d", WireHeaderLenV8+len(payload), len(pkt))
	}

	if pkt[0] != 0x06 {
		t.Fatalf("offset 0 magic = 0x%02x, want 0x06", pkt[0])
	}
	if pkt[1] != FlagV8IsKey {
		t.Fatalf("offset 1 flags = 0x%02x, want 0x%02x", pkt[1], FlagV8IsKey)
	}
	if got := binary.LittleEndian.Uint16(pkt[2:4]); got != 1920 {
		t.Fatalf("offset 2..4 width = %d, want 1920", got)
	}
	if got := binary.LittleEndian.Uint16(pkt[4:6]); got != 1080 {
		t.Fatalf("offset 4..6 height = %d, want 1080", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[6:10]); got != 7 {
		t.Fatalf("offset 6..10 epoch = %d, want 7", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[10:14]); got != 42 {
		t.Fatalf("offset 10..14 fid = %d, want 42", got)
	}
	if got := binary.LittleEndian.Uint64(pkt[14:22]); got != 0x0102030405060708 {
		t.Fatalf("offset 14..22 serverPtsUs = 0x%x, want 0x0102030405060708", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[22:26]); got != 915 {
		t.Fatalf("offset 22..26 grabConvUs = %d, want 915", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[26:30]); got != 1280 {
		t.Fatalf("offset 26..30 encUs = %d, want 1280", got)
	}
	if got := binary.LittleEndian.Uint16(pkt[30:32]); got != 296 {
		t.Fatalf("offset 30..32 crfQ4 = %d, want 296 (18.5 * 16)", got)
	}

	dec, outPayload, err := DecodeV8Header(pkt)
	if err != nil {
		t.Fatalf("DecodeV8Header error: %v", err)
	}
	if dec != hdr {
		t.Fatalf("decoded header mismatch:\n got: %+v\nwant: %+v", dec, hdr)
	}
	if !bytes.Equal(outPayload, payload) {
		t.Fatalf("payload mismatch: got %x want %x", outPayload, payload)
	}
	if math.Abs(float64(DecodeCRFQ4(dec.CRFQ4)-18.5)) > 1e-6 {
		t.Fatalf("DecodeCRFQ4 = %v, want 18.5", DecodeCRFQ4(dec.CRFQ4))
	}

	if _, _, err := DecodeV8Header(pkt[:WireHeaderLenV8-1]); err == nil {
		t.Fatalf("expected error for truncated packet")
	}
	badMagic := append([]byte(nil), pkt...)
	badMagic[0] = 0x05
	if _, _, err := DecodeV8Header(badMagic); err == nil {
		t.Fatalf("expected error for wrong magic byte")
	}
}

func TestCodecInfoForStream_SpecLevels(t *testing.T) {
	cases := []struct {
		codec       FrameCodec
		chroma      ChromaMode
		w, h, fps   int
		wantCodec   string
		wantProfile string
	}{
		// H.264 4:2:0
		{CodecTypeH264, Chroma420, 1280, 720, 60, "avc1.640028", ProfileH264HighHW},    // L4.0
		{CodecTypeH264, Chroma420, 1280, 720, 120, "avc1.64002A", ProfileH264HighHW},   // L4.2
		{CodecTypeH264, Chroma420, 1920, 1080, 60, "avc1.64002A", ProfileH264HighHW},   // L4.2
		{CodecTypeH264, Chroma420, 1920, 1080, 120, "avc1.640033", ProfileH264HighHW},  // L5.1
		{CodecTypeH264, Chroma420, 3024, 1964, 60, "avc1.640034", ProfileH264HighHW},   // L5.2 Retina60
		{CodecTypeH264, Chroma420, 3024, 1964, 120, "avc1.64003C", ProfileH264HighHW},  // L6.0 Retina120
		{CodecTypeH264, Chroma420, 3840, 2160, 60, "avc1.640034", ProfileH264HighHW},   // L5.2 4K60
		{CodecTypeH264, Chroma420, 3840, 2160, 120, "avc1.64003C", ProfileH264HighHW},  // L6.0 4K120
		// H.264 4:4:4
		{CodecTypeH264, Chroma444, 1280, 720, 60, "avc1.F40028", ProfileH264High444HW},
		{CodecTypeH264, Chroma444, 1920, 1080, 120, "avc1.F40033", ProfileH264High444HW},
		{CodecTypeH264, Chroma444, 3024, 1964, 60, "avc1.F40034", ProfileH264High444HW},
		{CodecTypeH264, Chroma444, 3024, 1964, 120, "avc1.F4003C", ProfileH264High444HW},
		// HEVC 4:2:0
		{CodecTypeHEVC, Chroma420, 1280, 720, 60, "hvc1.1.6.L120.90", ProfileHEVCHW},   // L4.0
		{CodecTypeHEVC, Chroma420, 1280, 720, 120, "hvc1.1.6.L123.90", ProfileHEVCHW},  // L4.1
		{CodecTypeHEVC, Chroma420, 1920, 1080, 60, "hvc1.1.6.L123.90", ProfileHEVCHW},  // L4.1
		{CodecTypeHEVC, Chroma420, 1920, 1080, 120, "hvc1.1.6.L150.90", ProfileHEVCHW}, // L5.0
		{CodecTypeHEVC, Chroma420, 3024, 1964, 60, "hvc1.1.6.L153.90", ProfileHEVCHW},  // L5.1 Retina60
		{CodecTypeHEVC, Chroma420, 3024, 1964, 120, "hvc1.1.6.L156.90", ProfileHEVCHW}, // L5.2 Retina120
		{CodecTypeHEVC, Chroma420, 3840, 2160, 60, "hvc1.1.6.L153.90", ProfileHEVCHW},  // L5.1 4K60
		{CodecTypeHEVC, Chroma420, 3840, 2160, 120, "hvc1.1.6.L156.90", ProfileHEVCHW}, // L5.2 4K120
		{CodecTypeHEVC, Chroma420, 7680, 4320, 60, "hvc1.1.6.L183.90", ProfileHEVCHW},  // L6.1 8K60
		// HEVC 4:4:4
		{CodecTypeHEVC, Chroma444, 1280, 720, 60, "hvc1.4.10.L120.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 1280, 720, 120, "hvc1.4.10.L123.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 1920, 1080, 60, "hvc1.4.10.L123.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 1920, 1080, 120, "hvc1.4.10.L150.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 3024, 1964, 60, "hvc1.4.10.L153.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 3024, 1964, 120, "hvc1.4.10.L156.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 3840, 2160, 120, "hvc1.4.10.L156.90", ProfileHEVC444HW},
	}

	for _, tc := range cases {
		gotCodec, gotProf := CodecInfoForStream(tc.codec, tc.chroma, tc.w, tc.h, tc.fps)
		if gotCodec != tc.wantCodec || gotProf != tc.wantProfile {
			t.Fatalf("CodecInfoForStream(%s,%s,%dx%d@%d) = (%q,%q), want (%q,%q)",
				tc.codec, tc.chroma, tc.w, tc.h, tc.fps, gotCodec, gotProf, tc.wantCodec, tc.wantProfile)
		}
	}

	// Verify V8Broadcaster.BuildHello() carries Retina 3024x1964 HEVC 4:4:4 spec levels.
	b60 := NewV8Broadcaster(BroadcasterConfig{
		Width: 3024, Height: 1964, FPS: 60, Codec: CodecTypeHEVC, Chroma: Chroma444,
	})
	defer b60.Close()
	if h := b60.BuildHello(); h.Codec != "hvc1.4.10.L153.90" || h.Chroma != "444" {
		t.Fatalf("Retina60 BuildHello got %+v, want hvc1.4.10.L153.90", h)
	}

	b120 := NewV8Broadcaster(BroadcasterConfig{
		Width: 3024, Height: 1964, FPS: 120, Codec: CodecTypeHEVC, Chroma: Chroma444,
	})
	defer b120.Close()
	if h := b120.BuildHello(); h.Codec != "hvc1.4.10.L156.90" || h.Chroma != "444" {
		t.Fatalf("Retina120 BuildHello got %+v, want hvc1.4.10.L156.90", h)
	}
}

func TestComputeAdaptiveCRFAndBitrateSteering(t *testing.T) {
	crf, roi := ComputeAdaptiveCRF(18.0, 20.0, 0.0)
	if crf != 18.0 || !roi {
		t.Fatalf("got crf=%.1f roi=%v, want 18.0 true", crf, roi)
	}
	crf, roi = ComputeAdaptiveCRF(18.0, 42.5, 2.0)
	if math.Abs(float64(crf-22.5)) > 0.01 || roi {
		t.Fatalf("got crf=%.2f roi=%v, want 22.5 false", crf, roi)
	}
	kbps0, q0 := ComputeTargetBitrateKbps(8000, 0)
	kbps8, q8 := ComputeTargetBitrateKbps(8000, 8)
	if kbps0 != 8000 || kbps8 >= kbps0 || kbps8 < MinBitrateKbps {
		t.Fatalf("unexpected bitrate steering: clean=%d congested=%d", kbps0, kbps8)
	}
	if q8 >= q0 {
		t.Fatalf("expected congested quality %.2f < clean quality %.2f", q8, q0)
	}
}

func TestFlowController_GateNeverBelow3_Stalled2000ms_AndCRFDelta(t *testing.T) {
	fc := NewFlowController()
	t0 := time.Now()

	// Unacked client never gates.
	for i := uint32(1); i <= 10; i++ {
		fc.OnFrameSent(1, 1, i, 4000, t0.Add(time.Duration(i)*16*time.Millisecond))
	}
	if !fc.FlowOK(t0.Add(200*time.Millisecond), 16.667) {
		t.Fatalf("legacy client without ACKs should never gate capture")
	}

	// Establish baseline minRtt = 40ms.
	fc.OnFrameSent(2, 1, 1, 3000, t0)
	fc.OnFrameAck(2, 1, 1, t0.Add(40*time.Millisecond))
	if !fc.FlowOK(t0.Add(45*time.Millisecond), 16.667) {
		t.Fatalf("clean client should allow capture")
	}
	if d := fc.EffectiveCRFDelta(t0.Add(45 * time.Millisecond)); d != 0 {
		t.Fatalf("clean queue should have crfDelta=0, got %.2f", d)
	}

	// < 3 inflight frames must NEVER gate even when oldestAgeMs > minRtt + 120ms.
	fc.OnFrameSent(2, 1, 2, 4000, t0.Add(50*time.Millisecond))
	fc.OnFrameSent(2, 1, 3, 4000, t0.Add(66*time.Millisecond))
	if !fc.FlowOK(t0.Add(500*time.Millisecond), 16.667) {
		t.Fatalf("client with only 2 inflight frames must NEVER gate capture")
	}
	fc.RemoveClient(2)

	// >= 3 inflight frames exceeding maxN DOES gate.
	fc.OnFrameSent(4, 1, 1, 3000, t0)
	fc.OnFrameAck(4, 1, 1, t0.Add(40*time.Millisecond))
	for i := uint32(2); i <= 10; i++ {
		fc.OnFrameSent(4, 1, i, 6000, t0.Add(50*time.Millisecond+time.Duration(i)*16*time.Millisecond))
	}
	if fc.FlowOK(t0.Add(220*time.Millisecond), 16.667) {
		t.Fatalf("expected FlowOK=false when inflight >= maxN")
	}

	// Congestion ramps crfDelta up; drain recovers back to 0.
	cur := t0.Add(400 * time.Millisecond)
	var peakDelta float32
	for step := 0; step < 12; step++ {
		fid := uint32(100 + step)
		fc.OnFrameSent(4, 1, fid, 5000, cur)
		fc.OnFrameAck(4, 1, fid, cur.Add(95*time.Millisecond))
		d := fc.EffectiveCRFDelta(cur.Add(100 * time.Millisecond))
		if d > peakDelta {
			peakDelta = d
		}
		cur = cur.Add(300 * time.Millisecond)
	}
	if peakDelta < 2.0 {
		t.Fatalf("expected crfDelta to ramp up under >25ms queue, got peak %.2f", peakDelta)
	}
	for step := 0; step < 25; step++ {
		fid := uint32(200 + step)
		fc.OnFrameSent(4, 1, fid, 3000, cur)
		fc.OnFrameAck(4, 1, fid, cur.Add(42*time.Millisecond))
		_ = fc.EffectiveCRFDelta(cur.Add(50 * time.Millisecond))
		cur = cur.Add(450 * time.Millisecond)
	}
	if got := fc.EffectiveCRFDelta(cur); got != 0 {
		t.Fatalf("expected crfDelta to recover to 0, got %.2f", got)
	}

	// Stalled >2000ms resets instead of blocking.
	fc.OnFrameSent(5, 1, 1, 1000, t0)
	fc.OnFrameAck(5, 1, 1, t0.Add(20*time.Millisecond))
	for i := uint32(2); i <= 5; i++ {
		fc.OnFrameSent(5, 1, i, 1000, t0.Add(30*time.Millisecond+time.Duration(i)*16*time.Millisecond))
	}
	if !fc.FlowOK(t0.Add(2200*time.Millisecond), 16.667) {
		t.Fatalf("stalled client >2000ms should reset instead of gating capture")
	}
	if fc.Stats().StalledResets == 0 {
		t.Fatalf("expected StalledResets > 0")
	}
}

func TestCrossPlatformStubs(t *testing.T) {
	if _, err := NewNVENCEncoder(EncoderConfig{Width: 1280, Height: 720}); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("expected ErrBackendUnavailable for NVENC stub, got %v", err)
	}
	if _, err := NewVAAPIEncoder(EncoderConfig{Width: 1280, Height: 720}); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("expected ErrBackendUnavailable for VAAPI stub, got %v", err)
	}
	if _, err := NewDXGICapturer(1280, 720, 60); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("expected ErrBackendUnavailable for DXGI stub, got %v", err)
	}
}

type mockCapturer struct {
	w, h    int
	stopped atomic.Bool
}

func (m *mockCapturer) Start() error { return nil }
func (m *mockCapturer) WaitFrame(timeoutMs int) (*CapturedFrame, error) {
	if m.stopped.Load() {
		return nil, errors.New("stopped")
	}
	time.Sleep(time.Duration(min(timeoutMs, 5)) * time.Millisecond)
	return &CapturedFrame{Width: m.w, Height: m.h, GrabUs: 120, DirtyPct: 15, DirtyRects: 1, HasDirty: true}, nil
}
func (m *mockCapturer) Stop() error          { m.stopped.Store(true); return nil }
func (m *mockCapturer) Dimensions() (int, int) { return m.w, m.h }
func (m *mockCapturer) Backend() string      { return "mock-capture" }

type mockEncoder struct {
	mu          sync.Mutex
	rateUpdates int
}

func (m *mockEncoder) Encode(f *CapturedFrame, forceIDR bool) (*EncodedFrame, error) {
	data := []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x22}
	if forceIDR {
		data = []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x28, 0x00, 0x00, 0x00, 0x01, 0x68, 0xee, 0x3c, 0x80, 0x00, 0x00, 0x00, 0x01, 0x65, 0x88}
	}
	return &EncodedFrame{Data: data, IsKeyframe: forceIDR, EncodeUs: 850, EffectiveCRF: 18.0, BitrateKbps: 8000, PtsUs: f.PtsUs}, nil
}
func (m *mockEncoder) UpdateRate(_ int, _ float32) error {
	m.mu.Lock()
	m.rateUpdates++
	m.mu.Unlock()
	return nil
}
func (m *mockEncoder) CodecInfo() (string, string) { return CodecH264HighHW, ProfileH264HighHW }
func (m *mockEncoder) Backend() string             { return "mock-hw" }
func (m *mockEncoder) UsingHardware() bool         { return true }
func (m *mockEncoder) Close() error                { return nil }

func TestHTTPStatsAndWebSocketHelloAnd0x06Protocol(t *testing.T) {
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:  1280,
		Height: 720,
		FPS:    60,
		Codec:  CodecTypeH264,
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	srv := httptest.NewServer(NewHTTPMux(b, &NoopInputInjector{}))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("/healthz error: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d", resp.StatusCode)
	}

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("/ws dial error: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, rawHello, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read hello error: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text hello, got %d", mt)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		t.Fatalf("hello json error: %v", err)
	}
	if hello.Type != "hello" || hello.Codec != "avc1.640028" || hello.Profile != "high-hw" ||
		hello.W != 1280 || hello.H != 720 || hello.FPS != 60 {
		t.Fatalf("unexpected hello: %+v (raw=%s)", hello, string(rawHello))
	}

	// Receive keyframe + delta frame (skipping non-0x06 binary packets like 0x09 cursor).
	var raw0 []byte
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read frame 0 error=%v mt=%d", err, mt)
		}
		if mt == websocket.BinaryMessage && len(data) > 0 && data[0] == WireMagicV8 {
			raw0 = data
			break
		}
	}
	if len(raw0) == 0 {
		t.Fatalf("timed out waiting for 0x06 frame 0")
	}
	hdr0, payload0, err := DecodeV8Header(raw0)
	if err != nil {
		t.Fatalf("decode frame 0 error: %v", err)
	}
	if hdr0.Flags&FlagV8IsKey == 0 || hdr0.Width != 1280 || hdr0.Height != 720 {
		t.Fatalf("unexpected frame 0 header: %+v", hdr0)
	}
	if !bytes.HasPrefix(payload0, []byte{0x00, 0x00, 0x00, 0x01, 0x67}) {
		t.Fatalf("expected SPS Annex-B prefix, got %x", payload0[:min(8, len(payload0))])
	}

	if err := conn.WriteJSON(map[string]any{"t": "ack", "ep": hdr0.Epoch, "fid": hdr0.FrameID}); err != nil {
		t.Fatalf("write ack error: %v", err)
	}

	// Verify /stats JSON schema.
	resp, err = http.Get(srv.URL + "/stats")
	if err != nil {
		t.Fatalf("/stats error: %v", err)
	}
	var statsMap map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&statsMap); err != nil {
		resp.Body.Close()
		t.Fatalf("/stats decode error: %v", err)
	}
	resp.Body.Close()
	for _, k := range []string{
		"engine", "backend", "codec", "profile", "width", "height", "fps", "live_fps",
		"mbps", "live_mbps", "grab_ms", "convert_ms", "enc_ms", "cpu_pct", "idle",
		"encoded", "bytes_total", "keyframes", "avg_kb", "max_kb", "epoch", "crf", "flow",
	} {
		if _, ok := statsMap[k]; !ok {
			t.Fatalf("/stats missing required key %q", k)
		}
	}
}

func TestCanonicalHelloPongScrollAckAndHideCursorDefault(t *testing.T) {
	// 1. HelloMessage always serializes canonical keys even when audio=false & allow_input=false.
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:             1280,
		Height:            720,
		FPS:               60,
		Codec:             CodecTypeHEVC,
		Chroma:            Chroma444,
		AllowInput:        false,
		Audio:             false,
		CursorProvider:    NewDemoCursorProvider(),
		ClipboardProvider: NewMemoryClipboard(),
	})
	defer b.Close()

	rawHello, err := json.Marshal(b.BuildHello())
	if err != nil {
		t.Fatalf("marshal hello: %v", err)
	}
	var hm map[string]any
	if err := json.Unmarshal(rawHello, &hm); err != nil {
		t.Fatalf("unmarshal hello map: %v", err)
	}
	for _, k := range []string{"t", "codec", "profile", "chroma", "w", "h", "fps", "audio", "allow_input"} {
		if _, ok := hm[k]; !ok {
			t.Fatalf("HelloMessage JSON missing required key %q: %s", k, string(rawHello))
		}
	}
	if hm["chroma"] != "444" {
		t.Fatalf("hello chroma = %v, want 444", hm["chroma"])
	}

	// 2. Pong always carries exact ts + scrollAck: true.
	const ts = 1766912345678.5
	pongRaw := BuildPongJSON(ts)
	var pm PongMessage
	if err := json.Unmarshal([]byte(pongRaw), &pm); err != nil {
		t.Fatalf("unmarshal pong: %v (%s)", err, pongRaw)
	}
	if pm.Type != "pong" || pm.TS != ts || !pm.ScrollAck {
		t.Fatalf("unexpected pong: %+v (raw=%s)", pm, pongRaw)
	}

	// 3. ScrollAck with bounds carries rect=[0,0,w,h] & moved=true on non-zero scroll, moved=false on zero.
	ackMovedRaw := BuildScrollAckWithBoundsJSON(11, 0, 80, 1920, 1080)
	var ackMoved ScrollAckMessage
	if err := json.Unmarshal([]byte(ackMovedRaw), &ackMoved); err != nil {
		t.Fatalf("unmarshal scrollAck moved: %v", err)
	}
	if ackMoved.Moved == nil || !*ackMoved.Moved || len(ackMoved.Rect) != 4 || ackMoved.Rect[2] != 1920 || ackMoved.Rect[3] != 1080 {
		t.Fatalf("unexpected moved scrollAck: %+v", ackMoved)
	}
	ackZeroRaw := BuildScrollAckWithBoundsJSON(12, 0, 0, 1920, 1080)
	var ackZero ScrollAckMessage
	if err := json.Unmarshal([]byte(ackZeroRaw), &ackZero); err != nil {
		t.Fatalf("unmarshal scrollAck zero: %v", err)
	}
	if ackZero.Moved == nil || *ackZero.Moved || len(ackZero.Rect) != 0 {
		t.Fatalf("unexpected zero scrollAck: %+v", ackZero)
	}

	// 4. --hide-remote-cursor env default is true (Open-6), overridable to false.
	t.Setenv("PULSE_HIDE_REMOTE_CURSOR", "")
	if !envBoolOr("PULSE_HIDE_REMOTE_CURSOR", true) {
		t.Fatalf("expected PULSE_HIDE_REMOTE_CURSOR default true")
	}
	t.Setenv("PULSE_HIDE_REMOTE_CURSOR", "0")
	if envBoolOr("PULSE_HIDE_REMOTE_CURSOR", true) {
		t.Fatalf("expected PULSE_HIDE_REMOTE_CURSOR=0 to return false")
	}
}

type codecTrackingMockEncoder struct {
	codec  FrameCodec
	chroma ChromaMode
	w, h   int
	fps    int
	idrCnt *atomic.Int32
}

func (m *codecTrackingMockEncoder) Encode(f *CapturedFrame, forceIDR bool) (*EncodedFrame, error) {
	if forceIDR && m.idrCnt != nil {
		m.idrCnt.Add(1)
	}
	data := []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x22}
	if forceIDR {
		data = []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x28, 0x00, 0x00, 0x00, 0x01, 0x65, 0x88}
	}
	return &EncodedFrame{
		Data:         data,
		IsKeyframe:   forceIDR,
		Is444:        m.chroma == Chroma444,
		EncodeUs:     400,
		EffectiveCRF: 18.0,
		BitrateKbps:  8000,
		PtsUs:        f.PtsUs,
	}, nil
}
func (m *codecTrackingMockEncoder) UpdateRate(_ int, _ float32) error { return nil }
func (m *codecTrackingMockEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(m.codec, m.chroma, m.w, m.h, m.fps)
}
func (m *codecTrackingMockEncoder) Backend() string     { return "mock-hw-" + string(m.codec) }
func (m *codecTrackingMockEncoder) UsingHardware() bool { return true }
func (m *codecTrackingMockEncoder) Close() error        { return nil }

func TestWSControlParity_KF_Ping_PauseResume_Resize_Caps(t *testing.T) {
	var idrCnt atomic.Int32
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:             1280,
		Height:            720,
		FPS:               60,
		Codec:             CodecTypeHEVC,
		Chroma:            Chroma444,
		CursorProvider:    NewDemoCursorProvider(),
		ClipboardProvider: NewMemoryClipboard(),
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(cfg EncoderConfig) (FrameEncoder, error) {
			return &codecTrackingMockEncoder{
				codec:  cfg.Codec,
				chroma: cfg.Chroma,
				w:      cfg.Width,
				h:      cfg.Height,
				fps:    cfg.FPS,
				idrCnt: &idrCnt,
			}, nil
		},
	})
	defer b.Close()

	srv := httptest.NewServer(NewHTTPMux(b, &NoopInputInjector{}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("/ws dial failed: %v", err)
	}
	defer conn.Close()

	// Read initial HEVC 4:4:4 hello.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, rawHello, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read initial hello: %v", err)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil || hello.Chroma != "444" {
		t.Fatalf("unexpected initial hello: %+v err=%v", hello, err)
	}

	// Wait for initial IDR frame.
	waitForIDR := func(label string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_ = conn.SetReadDeadline(deadline)
			mt, data, rerr := conn.ReadMessage()
			if rerr != nil {
				t.Fatalf("%s: read failed: %v", label, rerr)
			}
			if mt == websocket.BinaryMessage && len(data) >= WireHeaderLenV8 && data[0] == WireMagicV8 {
				hdr, _, derr := DecodeV8Header(data)
				if derr == nil && hdr.Flags&FlagV8IsKey != 0 {
					return
				}
			}
		}
		t.Fatalf("%s: timed out waiting for IDR frame", label)
	}
	waitForIDR("initial")

	// 1. Ping -> Pong with scrollAck: true.
	if err := conn.WriteJSON(map[string]any{"t": "ping", "ts": 123456.25}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	var gotPong *PongMessage
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, rerr := conn.ReadMessage()
		if rerr != nil {
			t.Fatalf("read pong: %v", rerr)
		}
		if mt != websocket.TextMessage {
			continue
		}
		var p PongMessage
		if json.Unmarshal(data, &p) == nil && p.Type == "pong" {
			gotPong = &p
			break
		}
	}
	if gotPong == nil || gotPong.TS != 123456.25 || !gotPong.ScrollAck {
		t.Fatalf("unexpected pong: %+v", gotPong)
	}

	// 2. Both { t: "kf" } and { t: "kf", force: true } trigger immediate IDR.
	beforeKF := idrCnt.Load()
	if err := conn.WriteJSON(map[string]any{"t": "kf"}); err != nil {
		t.Fatalf("write kf: %v", err)
	}
	waitForIDR("kf")
	if idrCnt.Load() <= beforeKF {
		t.Fatalf("expected IDR count to increment on {t:kf}")
	}

	beforeForceKF := idrCnt.Load()
	if err := conn.WriteJSON(map[string]any{"t": "kf", "force": true}); err != nil {
		t.Fatalf("write kf force: %v", err)
	}
	waitForIDR("kf-force")
	if idrCnt.Load() <= beforeForceKF {
		t.Fatalf("expected IDR count to increment on {t:kf, force:true}")
	}

	// 3. { t: "pause" } + { t: "resize" } + { t: "resume" } triggers immediate IDR without error.
	if err := conn.WriteJSON(map[string]any{"t": "pause"}); err != nil {
		t.Fatalf("write pause: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{"t": "resize", "w": 1024, "h": 640}); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	beforeResume := idrCnt.Load()
	if err := conn.WriteJSON(map[string]any{"t": "resume"}); err != nil {
		t.Fatalf("write resume: %v", err)
	}
	waitForIDR("resume")
	if idrCnt.Load() <= beforeResume {
		t.Fatalf("expected IDR count to increment on {t:resume}")
	}

	// 4. { t: "caps", h264_444: false, hevc_444: false } switches HEVC 4:4:4 -> H.264 4:2:0 cleanly.
	if err := conn.WriteJSON(map[string]any{"t": "caps", "h264_444": false, "hevc_444": false}); err != nil {
		t.Fatalf("write caps: %v", err)
	}
	var updatedHello *HelloMessage
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, rerr := conn.ReadMessage()
		if rerr != nil {
			t.Fatalf("read after caps: %v", rerr)
		}
		if mt != websocket.TextMessage {
			continue
		}
		var h HelloMessage
		if json.Unmarshal(data, &h) == nil && h.Type == "hello" && h.Chroma == "420" {
			updatedHello = &h
			break
		}
	}
	if updatedHello == nil || !strings.HasPrefix(updatedHello.Codec, "avc1.6400") || updatedHello.Chroma != "420" {
		t.Fatalf("expected H.264 4:2:0 fallback hello after caps, got %+v", updatedHello)
	}
}
