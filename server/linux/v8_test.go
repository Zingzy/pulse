package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWireV8HeaderRoundTripAndByteLayout(t *testing.T) {
	payload := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0xf4, 0x00, 0x28, 0xaa, 0xbb}
	hdr := V8FrameHeader{
		Magic:       WireMagicV8,
		Flags:       FlagV8IsKey | FlagV8Is444,
		Width:       1920,
		Height:      1080,
		Epoch:       7,
		FrameID:     42,
		ServerPtsUs: 0x0102030405060708,
		GrabConvUs:  915,
		EncUs:       3120,
		CRFQ4:       EncodeCRFQ4(18.5),
	}

	pkt := EncodeV8Frame(hdr, payload)
	if len(pkt) != WireHeaderLenV8+len(payload) {
		t.Fatalf("expected packet length %d, got %d", WireHeaderLenV8+len(payload), len(pkt))
	}

	// Verify exact little-endian wire layout byte-for-byte.
	if pkt[0] != 0x06 {
		t.Fatalf("offset 0 magic = 0x%02x, want 0x06", pkt[0])
	}
	if pkt[1] != (FlagV8IsKey | FlagV8Is444) {
		t.Fatalf("offset 1 flags = 0x%02x, want 0x%02x", pkt[1], FlagV8IsKey|FlagV8Is444)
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
	if got := binary.LittleEndian.Uint32(pkt[26:30]); got != 3120 {
		t.Fatalf("offset 26..30 encUs = %d, want 3120", got)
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

	// Paintover flag test + CRF 10.0.
	po := EncodeV8Frame(V8FrameHeader{
		Flags: FlagV8IsPaintover | FlagV8Is444,
		CRFQ4: EncodeCRFQ4(PaintoverCRF),
	}, []byte{1, 2, 3})
	decPO, _, err := DecodeV8Header(po)
	if err != nil {
		t.Fatalf("paintover decode failed: %v", err)
	}
	if decPO.Flags&FlagV8IsPaintover == 0 || decPO.Flags&FlagV8Is444 == 0 || decPO.Flags&FlagV8IsKey != 0 {
		t.Fatalf("unexpected paintover flags: 0x%02x", decPO.Flags)
	}
	if decPO.CRFQ4 != 160 {
		t.Fatalf("expected CRF 10.0 -> 160, got %d", decPO.CRFQ4)
	}

	// Error paths.
	if _, _, err := DecodeV8Header(pkt[:WireHeaderLenV8-1]); err == nil {
		t.Fatalf("expected error for truncated packet")
	}
	badMagic := append([]byte(nil), pkt...)
	badMagic[0] = 0x05
	if _, _, err := DecodeV8Header(badMagic); err == nil {
		t.Fatalf("expected error for wrong magic byte")
	}
}

func TestComputeAdaptiveCRF(t *testing.T) {
	cases := []struct {
		name      string
		baseCRF   float32
		dirtyPct  float32
		flowDelta float32
		wantCRF   float32
		wantROI   bool
	}{
		{"cursor_tiny_dirty", 18.0, 2.0, 0.0, 18.0, true},
		{"ui_just_under_35", 18.0, 34.9, 0.0, 18.0, true},
		{"ui_with_flow_delta", 18.0, 12.0, 3.0, 21.0, true},
		{"blend_start_35", 18.0, 35.0, 0.0, 18.0, false},
		{"blend_mid_42_5", 18.0, 42.5, 0.0, 20.5, false},
		{"blend_mid_with_flow", 18.0, 42.5, 2.0, 22.5, false},
		{"motion_at_50", 18.0, 50.0, 0.0, 23.0, false},
		{"fullscreen_video_100", 18.0, 100.0, 0.0, 23.0, false},
		{"fullscreen_video_congested", 18.0, 95.0, 8.0, 31.0, false},
		{"custom_base_crf", 16.0, 100.0, 0.0, 21.0, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotCRF, gotROI := ComputeAdaptiveCRF(tc.baseCRF, tc.dirtyPct, tc.flowDelta)
			if math.Abs(float64(gotCRF-tc.wantCRF)) > 0.001 {
				t.Fatalf("crf = %.3f, want %.3f", gotCRF, tc.wantCRF)
			}
			if gotROI != tc.wantROI {
				t.Fatalf("useROI = %v, want %v", gotROI, tc.wantROI)
			}
		})
	}
}

func TestFlowController_GateNeverBelow3_Stalled2000ms_AndCRFDelta(t *testing.T) {
	fc := NewFlowController()
	t0 := time.Now()

	// 1. Unacked legacy client never gates capture.
	for i := uint32(1); i <= 10; i++ {
		fc.OnFrameSent(1, 1, i, 4000, t0.Add(time.Duration(i)*16*time.Millisecond))
	}
	if !fc.FlowOK(t0.Add(200*time.Millisecond), 16.667) {
		t.Fatalf("legacy client without ACKs should never gate capture")
	}

	// 2. Establish baseline minRtt = 40ms on client 2.
	fc.OnFrameSent(2, 1, 1, 3000, t0)
	fc.OnFrameAck(2, 1, 1, t0.Add(40*time.Millisecond))
	if !fc.FlowOK(t0.Add(45*time.Millisecond), 16.667) {
		t.Fatalf("clean client should allow capture")
	}
	if d := fc.EffectiveCRFDelta(t0.Add(45 * time.Millisecond)); d != 0 {
		t.Fatalf("clean queue should have crfDelta=0, got %.2f", d)
	}

	// 3. CRITICAL FIX: len(cs.inflight) < 3 must NEVER gate even if oldestAgeMs > minRtt + 120ms!
	fc.OnFrameSent(2, 1, 2, 4000, t0.Add(50*time.Millisecond))
	fc.OnFrameSent(2, 1, 3, 4000, t0.Add(66*time.Millisecond))
	if !fc.FlowOK(t0.Add(500*time.Millisecond), 16.667) {
		t.Fatalf("client with only 2 inflight frames must NEVER gate capture")
	}
	// Ack frames 2..3 cleanly at ~40ms? Actually remove/replace with clean baseline on client 4 for strict gating test.
	fc.RemoveClient(2)

	// 4. Active client with >= 3 inflight frames exceeding maxN DOES gate.
	fc.OnFrameSent(4, 1, 1, 3000, t0)
	fc.OnFrameAck(4, 1, 1, t0.Add(40*time.Millisecond))
	for i := uint32(2); i <= 10; i++ {
		fc.OnFrameSent(4, 1, i, 6000, t0.Add(50*time.Millisecond+time.Duration(i)*16*time.Millisecond))
	}
	if fc.FlowOK(t0.Add(220*time.Millisecond), 16.667) {
		t.Fatalf("expected FlowOK=false when inflight >= maxN")
	}

	// 5. Queue > 25ms steps EffectiveCRFDelta up toward +8.0; queue <= 12ms recovers smoothly back to 0.
	// Send bursts with +50ms queueing delay (90ms RTT vs 40ms minRtt -> queueMs > 25ms).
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
		if d < 0 || d > 8.0 {
			t.Fatalf("crfDelta out of [0,8] bounds: %.2f", d)
		}
		cur = cur.Add(300 * time.Millisecond)
	}
	if peakDelta < 2.0 {
		t.Fatalf("expected crfDelta to ramp up under >25ms queue, got peak %.2f", peakDelta)
	}

	// Now drain queue to <= 12ms (42ms RTT vs 40ms minRtt -> queueMs decays below 12ms).
	for step := 0; step < 25; step++ {
		fid := uint32(200 + step)
		fc.OnFrameSent(4, 1, fid, 3000, cur)
		fc.OnFrameAck(4, 1, fid, cur.Add(42*time.Millisecond))
		_ = fc.EffectiveCRFDelta(cur.Add(50 * time.Millisecond))
		cur = cur.Add(450 * time.Millisecond)
	}
	if got := fc.EffectiveCRFDelta(cur); got != 0 {
		t.Fatalf("expected crfDelta to recover smoothly to 0, got %.2f", got)
	}

	// 6. Stalled client > 2000ms resets inflight and never blocks capture.
	fc.OnFrameSent(5, 1, 1, 1000, t0)
	fc.OnFrameAck(5, 1, 1, t0.Add(20*time.Millisecond))
	for i := uint32(2); i <= 5; i++ {
		fc.OnFrameSent(5, 1, i, 1000, t0.Add(30*time.Millisecond+time.Duration(i)*16*time.Millisecond))
	}
	if !fc.FlowOK(t0.Add(2200*time.Millisecond), 16.667) {
		t.Fatalf("stalled client >2000ms should reset instead of gating capture")
	}
	st := fc.Stats()
	if st.StalledResets == 0 {
		t.Fatalf("expected StalledResets > 0 after >2000ms stall")
	}
}

func TestScreenWaitTracker_ChangeAndIdle(t *testing.T) {
	wt := NewScreenWaitTracker()
	wt.RecordChange(time.Now())

	// Immediate return when seq > since.
	req := httptest.NewRequest("GET", "/wait?change&since=0&timeout=500", nil)
	rec := httptest.NewRecorder()
	wt.HandleWait(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body["changed"] != true || body["timed_out"] != false {
		t.Fatalf("unexpected /wait?change response: %+v", body)
	}

	// Blocking change wakes promptly when RecordChange fires.
	done := make(chan map[string]any, 1)
	go func() {
		r := httptest.NewRequest("GET", "/wait?change&since=1&timeout=1000", nil)
		w := httptest.NewRecorder()
		wt.HandleWait(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		done <- out
	}()
	time.Sleep(25 * time.Millisecond)
	wt.RecordChange(time.Now())
	select {
	case out := <-done:
		if out["changed"] != true || out["timed_out"] != false {
			t.Fatalf("expected change wakeup, got %+v", out)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("timed out waiting for /wait?change wakeup")
	}

	// Idle wait succeeds once quiet for 40ms.
	req2 := httptest.NewRequest("GET", "/wait?idle=40&timeout=500", nil)
	rec2 := httptest.NewRecorder()
	wt.HandleWait(rec2, req2)
	var body2 map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &body2); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body2["timed_out"] != false {
		t.Fatalf("unexpected /wait?idle response: %+v", body2)
	}

	// Timeout case.
	req3 := httptest.NewRequest("GET", "/wait?change&since=99&timeout=60", nil)
	rec3 := httptest.NewRecorder()
	wt.HandleWait(rec3, req3)
	var body3 map[string]any
	if err := json.Unmarshal(rec3.Body.Bytes(), &body3); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	if body3["changed"] != false || body3["timed_out"] != true {
		t.Fatalf("expected timeout response, got %+v", body3)
	}
}

func TestComputeInputWakeTarget(t *testing.T) {
	t0 := time.Now()
	nextTick := t0.Add(16 * time.Millisecond)

	// No previous capture: target is now + 2.5ms.
	got := computeInputWakeTarget(t0, time.Time{}, nextTick)
	if got.Sub(t0) != inputWakePaintLead {
		t.Fatalf("expected %v lead, got %v", inputWakePaintLead, got.Sub(t0))
	}

	// Recent capture 2ms ago: clamped up to lastCapture + 8ms (= t0 + 6ms).
	got2 := computeInputWakeTarget(t0, t0.Add(-2*time.Millisecond), nextTick)
	if got2.Sub(t0) != 6*time.Millisecond {
		t.Fatalf("expected 6ms spacing clamp, got %v", got2.Sub(t0))
	}

	// Never exceeds nextTick.
	soonTick := t0.Add(1 * time.Millisecond)
	got3 := computeInputWakeTarget(t0, t0.Add(-2*time.Millisecond), soonTick)
	if !got3.Equal(soonTick) {
		t.Fatalf("expected nextTick cap, got %v vs %v", got3, soonTick)
	}
}

func TestHTTPStatsAndWebSocketHelloAnd0x06Stream(t *testing.T) {
	b := NewV8Broadcaster(":999", "superfast", 1920, 1080, 60, 18.0, 8000)
	defer b.Close()
	mux := newHTTPMux(b, nil, nil, nil, ":999", "/bin/true")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. /healthz
	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("/healthz GET error: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}

	// 2. /stats contains all required keys.
	resp, err = http.Get(srv.URL + "/stats")
	if err != nil {
		t.Fatalf("/stats GET error: %v", err)
	}
	var statsMap map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&statsMap); err != nil {
		resp.Body.Close()
		t.Fatalf("/stats json decode error: %v", err)
	}
	resp.Body.Close()

	requiredKeys := []string{
		"engine", "width", "height", "fps", "live_fps", "mbps", "live_mbps",
		"grab_ms", "convert_ms", "enc_ms", "cpu_pct", "idle", "encoded",
		"bytes_total", "keyframes", "paintovers", "avg_kb", "max_kb",
		"epoch", "crf", "flow",
	}
	for _, k := range requiredKeys {
		if _, ok := statsMap[k]; !ok {
			t.Fatalf("/stats missing required key %q", k)
		}
	}

	// 3. /ws hello + immediate IDR request + 0x06 binary frame + ack + kf.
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
		t.Fatalf("expected text hello message, got type %d", mt)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		t.Fatalf("unmarshal hello error: %v", err)
	}
	if hello.Type != "hello" || hello.Codec != "avc1.F40028" || hello.Profile != "high444" ||
		hello.W != 1920 || hello.H != 1080 || hello.FPS != 60 {
		t.Fatalf("unexpected hello payload: %+v (raw=%s)", hello, string(rawHello))
	}

	// Wait until broadcaster registers the client and sets forceIDR.
	deadline := time.Now().Add(500 * time.Millisecond)
	for b.viewerCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !b.forceIDR.Swap(false) {
		t.Fatalf("expected /ws connect to request an immediate IDR keyframe")
	}

	// Push a synthetic 0x06 keyframe and verify client receives it intact.
	annexB := []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84, 0x21}
	pkt := EncodeV8Frame(V8FrameHeader{
		Flags:       FlagV8IsKey | FlagV8Is444,
		Width:       1920,
		Height:      1080,
		Epoch:       1,
		FrameID:     0,
		ServerPtsUs: 123456,
		GrabConvUs:  450,
		EncUs:       2800,
		CRFQ4:       EncodeCRFQ4(18.0),
	}, annexB)
	b.broadcastFrame(pkt, 1, 0, true, time.Now())

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, rawFrame, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read binary frame error: %v", err)
	}
	if mt != websocket.BinaryMessage {
		t.Fatalf("expected binary frame, got type %d", mt)
	}
	decHdr, decPayload, err := DecodeV8Header(rawFrame)
	if err != nil {
		t.Fatalf("decode received frame error: %v", err)
	}
	if decHdr.Epoch != 1 || decHdr.FrameID != 0 || decHdr.CRFQ4 != EncodeCRFQ4(18.0) {
		t.Fatalf("unexpected received header: %+v", decHdr)
	}
	if !bytes.Equal(decPayload, annexB) {
		t.Fatalf("unexpected Annex-B payload: %x", decPayload)
	}

	// Send ACK and verify FlowController registers acked client.
	if err := conn.WriteJSON(map[string]any{"t": "ack", "ep": 1, "fid": 0}); err != nil {
		t.Fatalf("write ack error: %v", err)
	}
	// Send kf and verify forceIDR becomes true.
	if err := conn.WriteJSON(map[string]any{"t": "kf"}); err != nil {
		t.Fatalf("write kf error: %v", err)
	}

	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if b.FlowController().Stats().AckedClients == 1 && b.forceIDR.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := b.FlowController().Stats().AckedClients; got != 1 {
		t.Fatalf("expected AckedClients=1 after ack, got %d", got)
	}
	if !b.forceIDR.Load() {
		t.Fatalf("expected forceIDR=true after kf message")
	}
}

func TestClampResizeDimensions(t *testing.T) {
	cases := []struct {
		inW, inH     int
		wantW, wantH int
	}{
		{0, 0, 320, 240},
		{-100, -50, 320, 240},
		{319, 239, 320, 240},
		{320, 240, 320, 240},
		{321, 241, 320, 240},
		{1441, 901, 1440, 900},
		{1919, 1079, 1918, 1078},
		{1920, 1080, 1920, 1080},
		{3840, 2160, 3840, 2160},
		{3841, 2161, 3840, 2160},
		{7680, 4320, 3840, 2160},
	}
	for _, tc := range cases {
		gotW, gotH := ClampResizeDimensions(tc.inW, tc.inH)
		if gotW != tc.wantW || gotH != tc.wantH {
			t.Fatalf("ClampResizeDimensions(%d,%d) = (%d,%d), want (%d,%d)",
				tc.inW, tc.inH, gotW, gotH, tc.wantW, tc.wantH)
		}
		if gotW%2 != 0 || gotH%2 != 0 {
			t.Fatalf("ClampResizeDimensions(%d,%d) returned odd size (%d,%d)",
				tc.inW, tc.inH, gotW, gotH)
		}
	}
}

func TestParseXrandrQueryAndModeline(t *testing.T) {
	xrandrOut := `Screen 0: minimum 320 x 200, current 1920 x 1080, maximum 8192 x 8192
HDMI-1 connected 1280x720+0+0 (normal left inverted right x axis y axis) 0mm x 0mm
   1280x720      60.00*
DUMMY0 connected primary 1920x1080+0+0 (normal left inverted right x axis y axis) 0mm x 0mm
   1920x1080     60.00*+
   1440x900      59.89
DP-1 disconnected (normal left inverted right x axis y axis)
`
	outName, modes := parseXrandrQuery(xrandrOut)
	if outName != "DUMMY0" {
		t.Fatalf("expected primary output DUMMY0, got %q", outName)
	}
	if !modes["1920x1080"] || !modes["1440x900"] || modes["1280x720"] {
		t.Fatalf("unexpected DUMMY0 modes: %+v", modes)
	}

	xvfbOut := `Screen 0: minimum 1 x 1, current 1920 x 1080, maximum 1920 x 1080
screen connected 1920x1080+0+0 0mm x 0mm
   1920x1080     0.00*
`
	outName2, modes2 := parseXrandrQuery(xvfbOut)
	if outName2 != "screen" || !modes2["1920x1080"] {
		t.Fatalf("unexpected xvfb parse: output=%q modes=%+v", outName2, modes2)
	}

	cvtOut := `# 1440x900 59.89 Hz (CVT 1.30MA) hsync: 55.93 kHz; pclk: 106.50 MHz
Modeline "1440x900_60.00"  106.50  1440 1528 1672 1904  900 903 909 934 -hsync +vsync
`
	modeName, args, ok := parseModeline(cvtOut)
	if !ok || modeName != "1440x900_60.00" {
		t.Fatalf("parseModeline failed: ok=%v name=%q", ok, modeName)
	}
	if len(args) != 11 || args[0] != "106.50" || args[10] != "+vsync" {
		t.Fatalf("unexpected modeline args: %+v", args)
	}

	if _, _, ok := parseModeline("no modeline here"); ok {
		t.Fatalf("expected parseModeline to reject malformed output")
	}

	env := envWithDisplay(":99")
	dispCount := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "DISPLAY=") {
			dispCount++
			if kv != "DISPLAY=:99" {
				t.Fatalf("unexpected DISPLAY entry: %q", kv)
			}
		}
	}
	if dispCount != 1 {
		t.Fatalf("expected exactly one DISPLAY env entry, got %d", dispCount)
	}
}

func TestInputEventResizeAndClipJSON(t *testing.T) {
	var ev1 InputEvent
	if err := json.Unmarshal([]byte(`{"t":"resize","w":1440,"h":900,"dpr":2}`), &ev1); err != nil {
		t.Fatalf("unmarshal resize w/h: %v", err)
	}
	w, h := ev1.ResizeDimensions()
	if ev1.Type != "resize" || w != 1440 || h != 900 || ev1.DPR != 2 {
		t.Fatalf("unexpected resize event: %+v", ev1)
	}

	var ev2 InputEvent
	if err := json.Unmarshal([]byte(`{"t":"resize","width":1280,"height":720}`), &ev2); err != nil {
		t.Fatalf("unmarshal resize width/height: %v", err)
	}
	w2, h2 := ev2.ResizeDimensions()
	if w2 != 1280 || h2 != 720 {
		t.Fatalf("expected 1280x720, got %dx%d", w2, h2)
	}

	var ev3 InputEvent
	if err := json.Unmarshal([]byte(`{"t":"clip","text":"hello host"}`), &ev3); err != nil {
		t.Fatalf("unmarshal clip text: %v", err)
	}
	if ev3.ClipboardText() != "hello host" {
		t.Fatalf("ClipboardText = %q, want %q", ev3.ClipboardText(), "hello host")
	}

	var ev4 InputEvent
	if err := json.Unmarshal([]byte(`{"t":"clip","clip":"alt clip"}`), &ev4); err != nil {
		t.Fatalf("unmarshal clip alt: %v", err)
	}
	if ev4.ClipboardText() != "alt clip" {
		t.Fatalf("ClipboardText = %q, want %q", ev4.ClipboardText(), "alt clip")
	}

	raw, err := json.Marshal(ClipboardMessage{Type: "clip", Text: "copied"})
	if err != nil {
		t.Fatalf("marshal ClipboardMessage: %v", err)
	}
	if string(raw) != `{"t":"clip","text":"copied"}` {
		t.Fatalf("unexpected ClipboardMessage JSON: %s", string(raw))
	}
}

func TestBroadcasterRequestResizeAndIntraRefresh(t *testing.T) {
	if DefaultPreset != "pulse-fast" {
		t.Fatalf("DefaultPreset = %q, want %q", DefaultPreset, "pulse-fast")
	}
	b := NewV8Broadcaster(":99", "", 1920, 1080, 60, 18.0, 8000)
	defer b.Close()
	if st := b.Stats(); st.Preset != "pulse-fast" || st.IntraRefresh {
		t.Fatalf("unexpected initial stats: preset=%q intra_refresh=%v", st.Preset, st.IntraRefresh)
	}

	var resizeCalls int
	var lastW, lastH int
	b.mu.Lock()
	b.applyResizeFn = func(_ string, w, h, _ int) error {
		resizeCalls++
		lastW, lastH = w, h
		// Simulate Xvfb without RandR mode switching: must not crash or fail RequestResize.
		return errors.New("xrandr unsupported on xvfb")
	}
	b.mu.Unlock()

	ep0 := b.Stats().Epoch
	gotW, gotH := b.RequestResize(1441, 901)
	if gotW != 1440 || gotH != 900 {
		t.Fatalf("RequestResize(1441,901) = (%d,%d), want (1440,900)", gotW, gotH)
	}
	if resizeCalls != 1 || lastW != 1440 || lastH != 900 {
		t.Fatalf("expected 1 applyResizeFn call at 1440x900, got calls=%d size=%dx%d", resizeCalls, lastW, lastH)
	}

	w, h := b.Dimensions()
	if w != 1440 || h != 900 {
		t.Fatalf("Dimensions() = (%d,%d), want (1440,900)", w, h)
	}
	hello := b.BuildHello()
	if hello.W != 1440 || hello.H != 900 {
		t.Fatalf("BuildHello() = %+v, want 1440x900", hello)
	}

	// Capture loop consumes reopenRequested, bumps epoch, and retains forceIDR.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if b.Stats().Epoch > ep0 && b.forceIDR.Load() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	ep1 := b.Stats().Epoch
	if ep1 <= ep0 {
		t.Fatalf("expected epoch to increment after RequestResize (before=%d after=%d)", ep0, ep1)
	}
	if !b.forceIDR.Load() {
		t.Fatalf("expected forceIDR=true after RequestResize")
	}

	// Duplicate RequestResize at same clamped size is an idempotent no-op.
	gotW2, gotH2 := b.RequestResize(1441, 900)
	if gotW2 != 1440 || gotH2 != 900 || resizeCalls != 1 {
		t.Fatalf("expected idempotent resize no-op, got (%d,%d) calls=%d", gotW2, gotH2, resizeCalls)
	}

	// Toggle optional intra-refresh flag cleanly.
	b.SetIntraRefresh(true)
	if !b.IntraRefresh() || !b.Stats().IntraRefresh {
		t.Fatalf("expected IntraRefresh=true after SetIntraRefresh(true)")
	}
	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if b.Stats().Epoch > ep1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b.Stats().Epoch <= ep1 {
		t.Fatalf("expected epoch bump on SetIntraRefresh toggle")
	}
}

func TestBroadcasterBidirectionalClipboard(t *testing.T) {
	// Top-level helpers must be safe even when no X11 clipboard utility is active.
	if err := SetClipboard(":99", "safe"); err != nil {
		t.Fatalf("SetClipboard stub error: %v", err)
	}
	if _, err := GetClipboard(":99"); err != nil {
		t.Fatalf("GetClipboard stub error: %v", err)
	}

	b := NewV8Broadcaster(":999", "pulse-fast", 1280, 720, 60, 18.0, 8000)
	defer b.Close()

	var clipMu sync.Mutex
	hostClip := ""
	b.clipMu.Lock()
	b.setClipFn = func(_ string, text string) error {
		clipMu.Lock()
		hostClip = text
		clipMu.Unlock()
		return nil
	}
	b.getClipFn = func(_ string) (string, error) {
		clipMu.Lock()
		defer clipMu.Unlock()
		return hostClip, nil
	}
	b.clipMu.Unlock()

	mux := newHTTPMux(b, nil, nil, nil, ":99", "/bin/true")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("/ws dial error: %v", err)
	}
	defer conn.Close()

	// Consume initial hello.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read hello: %v", err)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for b.viewerCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Client -> Host SetClipboard suppresses echo on subsequent PollClipboard.
	if err := b.SetClipboard("from browser"); err != nil {
		t.Fatalf("SetClipboard error: %v", err)
	}
	if txt, changed, err := b.PollClipboard(); err != nil || changed || txt != "from browser" {
		t.Fatalf("expected echo suppression after SetClipboard, got txt=%q changed=%v err=%v", txt, changed, err)
	}

	// Host clipboard update pushes {t:"clip", text} over WebSocket.
	clipMu.Lock()
	hostClip = "from linux host"
	clipMu.Unlock()

	txt, changed, err := b.PollClipboard()
	if err != nil || !changed || txt != "from linux host" {
		t.Fatalf("PollClipboard = (%q, %v, %v), want changed=true", txt, changed, err)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read clip ws message: %v", err)
	}
	if mt != websocket.TextMessage {
		t.Fatalf("expected text ws message for clip, got %d", mt)
	}
	var msg ClipboardMessage
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal clip message: %v", err)
	}
	if msg.Type != "clip" || msg.Text != "from linux host" {
		t.Fatalf("unexpected clip push: %+v", msg)
	}

	// Second poll with unchanged host clipboard must not re-broadcast.
	if _, changed2, err := b.PollClipboard(); err != nil || changed2 {
		t.Fatalf("expected no duplicate broadcast on unchanged clipboard, got changed=%v err=%v", changed2, err)
	}
}

func TestV8EngineCHarnessLibx264(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found on PATH")
	}
	pkgCfgPath, err := exec.LookPath("pkg-config")
	if err != nil {
		t.Skip("pkg-config not found on PATH")
	}
	cflagsRaw, err := exec.Command(pkgCfgPath, "--cflags", "x264").Output()
	if err != nil {
		t.Skip("libx264 pkg-config not available")
	}
	libsRaw, err := exec.Command(pkgCfgPath, "--libs", "x264").Output()
	if err != nil {
		t.Skip("libx264 pkg-config libs not available")
	}

	binPath := filepath.Join(t.TempDir(), "v8_engine_selftest")
	args := []string{
		"-O3", "-std=c11", "-Wall", "-Wextra", "-Werror",
		"-DV8_NO_X11", "-DV8_SELFTEST_MAIN",
	}
	args = append(args, strings.Fields(string(cflagsRaw))...)
	args = append(args, "v8_engine.c")
	args = append(args, strings.Fields(string(libsRaw))...)
	args = append(args, "-lm", "-o", binPath)

	compileOut, err := exec.Command(clangPath, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("clang compile v8_engine.c failed: %v\n%s", err, string(compileOut))
	}

	runOut, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("v8_engine_selftest execution failed: %v\n%s", err, string(runOut))
	}
	outStr := string(runOut)
	if !strings.Contains(outStr, "V8_ENGINE_SELFTEST: PASS") {
		t.Fatalf("expected V8_ENGINE_SELFTEST: PASS in output:\n%s", outStr)
	}
	t.Logf("\n%s", outStr)
}
