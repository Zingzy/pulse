package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type mockCursorProvider struct {
	mu      sync.Mutex
	avail   bool
	sample  CursorSample
	calls   atomic.Int64
	closed  atomic.Bool
}

func newMockCursorProvider(s CursorSample) *mockCursorProvider {
	return &mockCursorProvider{
		avail:  true,
		sample: s,
	}
}

func (m *mockCursorProvider) SetSample(s CursorSample) {
	m.mu.Lock()
	m.sample = s
	m.mu.Unlock()
}

func (m *mockCursorProvider) Available() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.avail && !m.closed.Load()
}

func (m *mockCursorProvider) Capture() (CursorSample, bool, error) {
	m.calls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.avail || m.closed.Load() {
		return CursorSample{}, false, nil
	}
	cp := make([]byte, len(m.sample.RGBA))
	copy(cp, m.sample.RGBA)
	return CursorSample{
		HotX: m.sample.HotX,
		HotY: m.sample.HotY,
		W:    m.sample.W,
		H:    m.sample.H,
		RGBA: cp,
	}, true, nil
}

func (m *mockCursorProvider) Close() error {
	m.closed.Store(true)
	return nil
}

func makeSolidCursorSample(w, h, hotX, hotY uint16, r, g, b, a uint8) CursorSample {
	rgba := make([]byte, int(w)*int(h)*4)
	for i := 0; i < int(w)*int(h); i++ {
		rgba[i*4+0] = r
		rgba[i*4+1] = g
		rgba[i*4+2] = b
		rgba[i*4+3] = a
	}
	return CursorSample{
		HotX: hotX,
		HotY: hotY,
		W:    w,
		H:    h,
		RGBA: rgba,
	}
}

func TestCursorDeduplicatorAndBounds(t *testing.T) {
	dedup := NewCursorDeduplicator()
	s1 := makeSolidCursorSample(16, 16, 2, 3, 255, 255, 255, 255)

	pkt1, h1, changed1, err := dedup.EncodeIfChanged(s1.HotX, s1.HotY, s1.W, s1.H, s1.RGBA)
	if err != nil || !changed1 || len(pkt1) != CursorWireHeaderLen+len(s1.RGBA) {
		t.Fatalf("first encode failed: len=%d changed=%v err=%v", len(pkt1), changed1, err)
	}
	if h1 != HashCursorRGBA(s1.RGBA) || h1 == 0 {
		t.Fatalf("unexpected hash: got 0x%x want 0x%x", h1, HashCursorRGBA(s1.RGBA))
	}

	// Identical pixels + hotspot must deduplicate.
	pktDup, hDup, changedDup, err := dedup.EncodeIfChanged(s1.HotX, s1.HotY, s1.W, s1.H, s1.RGBA)
	if err != nil || changedDup || pktDup != nil || hDup != h1 {
		t.Fatalf("expected dedup on identical cursor: pkt=%v h=0x%x changed=%v err=%v", pktDup != nil, hDup, changedDup, err)
	}

	// Same pixels but shifted hotspot MUST emit a new 0x09 packet.
	pktHot, _, changedHot, err := dedup.EncodeIfChanged(4, 3, s1.W, s1.H, s1.RGBA)
	if err != nil || !changedHot || pktHot == nil {
		t.Fatalf("expected emit on hotspot transition: changed=%v err=%v", changedHot, err)
	}

	// Different pixels MUST emit a new 0x09 packet.
	s2 := makeSolidCursorSample(16, 16, 4, 3, 34, 211, 238, 255)
	pkt2, h2, changed2, err := dedup.EncodeIfChanged(s2.HotX, s2.HotY, s2.W, s2.H, s2.RGBA)
	if err != nil || !changed2 || pkt2 == nil || h2 == h1 {
		t.Fatalf("expected emit on pixel transition: h2=0x%x changed=%v err=%v", h2, changed2, err)
	}

	st := dedup.Stats()
	if st.Sent != 3 || st.Deduped != 1 || st.LastHash != h2 {
		t.Fatalf("unexpected dedup stats: %+v", st)
	}

	// Defensive copy check on LastPacket.
	last := dedup.LastPacket()
	if !bytes.Equal(last, pkt2) {
		t.Fatalf("LastPacket mismatch")
	}
	last[0] = 0xFF
	if dedup.LastPacket()[0] != WireMagicCursor {
		t.Fatalf("LastPacket was not defensively copied")
	}

	// Invalid geometry must error cleanly.
	if _, _, _, err := dedup.EncodeIfChanged(16, 0, 16, 16, s1.RGBA); err == nil {
		t.Fatalf("expected error for out-of-bounds hotX")
	}
	if _, _, _, err := dedup.EncodeIfChanged(0, 0, 0, 16, nil); err == nil {
		t.Fatalf("expected error for zero width")
	}
	if _, _, _, err := dedup.EncodeIfChanged(0, 0, 16, 16, s1.RGBA[:10]); err == nil {
		t.Fatalf("expected error for RGBA length mismatch")
	}
}

func TestClampCursorDimensionsAndPlaneDownscale(t *testing.T) {
	w, h, hx, hy := ClampCursorDimensions(200, 200, 100, 50, CursorCaptureMaxDim)
	if w != 128 || h != 128 || hx != 64 || hy != 32 {
		t.Fatalf("ClampCursorDimensions(200x200) = (%d,%d,%d,%d), want (128,128,64,32)", w, h, hx, hy)
	}

	w2, h2, hx2, hy2 := ClampCursorDimensions(256, 128, 255, 127, CursorCaptureMaxDim)
	if w2 != 128 || h2 != 64 || hx2 != 127 || hy2 != 63 {
		t.Fatalf("ClampCursorDimensions(256x128) = (%d,%d,%d,%d), want (128,64,127,63)", w2, h2, hx2, hy2)
	}

	// CursorPlane must cap oversized provider bitmaps to <= 128x128 and dedup subsequent polls.
	oversized := makeSolidCursorSample(200, 200, 100, 50, 52, 211, 153, 255)
	prov := newMockCursorProvider(oversized)
	plane := NewCursorPlaneWithProvider(prov)
	defer plane.Close()

	pkt, changed, err := plane.Poll()
	if err != nil || !changed || len(pkt) == 0 {
		t.Fatalf("plane.Poll() first capture failed: changed=%v err=%v", changed, err)
	}
	dec, err := DecodeCursorFrame(pkt)
	if err != nil {
		t.Fatalf("DecodeCursorFrame failed: %v", err)
	}
	if dec.W != 128 || dec.H != 128 || dec.HotX != 64 || dec.HotY != 32 {
		t.Fatalf("unexpected clamped cursor frame: %dx%d hot=(%d,%d)", dec.W, dec.H, dec.HotX, dec.HotY)
	}

	pkt2, changed2, err := plane.Poll()
	if err != nil || changed2 || pkt2 != nil {
		t.Fatalf("expected second unchanged poll to dedup: changed=%v err=%v", changed2, err)
	}
}

func readWSCursorPacket(t *testing.T, conn *websocket.Conn, timeout time.Duration) CursorFrame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read waiting for 0x09 cursor failed: %v", err)
		}
		if mt != websocket.BinaryMessage || len(data) == 0 || data[0] != WireMagicCursor {
			continue
		}
		f, err := DecodeCursorFrame(data)
		if err != nil {
			t.Fatalf("DecodeCursorFrame failed: %v", err)
		}
		return f
	}
	t.Fatalf("timed out waiting for 0x09 cursor packet over /ws")
	return CursorFrame{}
}

func TestBroadcaster_CursorPlane_IdleZeroPoll_JoinCache_AndTransition(t *testing.T) {
	shape1 := makeSolidCursorSample(16, 16, 2, 2, 240, 244, 248, 255)
	shape2 := makeSolidCursorSample(24, 24, 6, 8, 34, 211, 238, 255)
	prov := newMockCursorProvider(shape1)

	b := NewV8Broadcaster(BroadcasterConfig{
		Width:              640,
		Height:             360,
		FPS:                30,
		Codec:              CodecTypeH264,
		CursorProvider:     prov,
		CursorPollInterval: 10 * time.Millisecond,
		ClipboardProvider:  NewMemoryClipboard(),
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	// 0 viewers => 0 cursor polls (0% CPU idle invariant).
	time.Sleep(55 * time.Millisecond)
	if calls := prov.calls.Load(); calls != 0 {
		t.Fatalf("expected 0 cursor polls while 0 viewers connected, got %d", calls)
	}

	wtSrv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr: "127.0.0.1:0",
		Host:       b,
		PacerConfig: PacerConfig{
			FPS: 30,
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := wtSrv.Start(); err != nil {
		t.Fatalf("wtSrv.Start: %v", err)
	}
	defer wtSrv.Close()
	b.SetWebTransportServer(wtSrv)

	httpSrv := httptest.NewServer(NewHTTPMux(b, &NoopInputInjector{}, WithWebTransport(wtSrv)))
	defer httpSrv.Close()

	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"

	// 1. First WS viewer joins -> triggers immediate poll -> receives shape 1 and caches hash in /api/stats.
	ws1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws1 dial failed: %v", err)
	}
	defer ws1.Close()

	c1 := readWSCursorPacket(t, ws1, 2*time.Second)
	wantHash1 := HashCursorRGBA(shape1.RGBA)
	if c1.W != 16 || c1.H != 16 || c1.HotX != 2 || c1.HotY != 2 || c1.Hash != wantHash1 {
		t.Fatalf("ws1 unexpected initial cursor: %+v wantHash=0x%x", c1, wantHash1)
	}

	resp, err := http.Get(httpSrv.URL + "/api/stats")
	if err != nil {
		t.Fatalf("GET /api/stats: %v", err)
	}
	var st V8Stats
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.CursorHash != wantHash1 {
		t.Fatalf("/api/stats cursorHash = 0x%x, want 0x%x", st.CursorHash, wantHash1)
	}

	// 2. Second WS viewer joins while shape is unchanged -> MUST immediately receive cached 0x09 packet!
	ws2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws2 dial failed: %v", err)
	}
	defer ws2.Close()

	c2 := readWSCursorPacket(t, ws2, 2*time.Second)
	if c2.Hash != wantHash1 || c2.W != 16 || c2.H != 16 {
		t.Fatalf("ws2 did not receive cached shape 1 on join: %+v", c2)
	}

	// 3. HTTP/3 WebTransport viewer joins -> MUST immediately receive cached 0x09 packet!
	dialer, _, wtConn, err := dialGPUWebTransport(t, wtSrv.URL("127.0.0.1"), wtSrv.CertHashSHA256Base64(), nil)
	if err != nil {
		t.Fatalf("WebTransport dial failed: %v", err)
	}
	defer dialer.Close()
	defer wtConn.CloseWithError(0, "test done")

	// Read cached 0x09 cursor from QUIC datagram (16x16 = 1037B <= UDPFECMaxPacketBytes) or uni stream.
	wtCursorCh := make(chan CursorFrame, 4)
	wtCtx, wtCancel := context.WithCancel(context.Background())
	defer wtCancel()
	go func() {
		for {
			d, err := wtConn.ReceiveDatagram(wtCtx)
			if err != nil {
				return
			}
			if len(d) >= CursorWireHeaderLen && d[0] == WireMagicCursor {
				if cf, err := DecodeCursorFrame(d); err == nil {
					wtCursorCh <- cf
				}
			}
		}
	}()
	go func() {
		for {
			uni, err := wtConn.AcceptUniStream(wtCtx)
			if err != nil {
				return
			}
			buf := make([]byte, CursorWireHeaderLen+CursorCaptureMaxDim*CursorCaptureMaxDim*4)
			total := 0
			for total < len(buf) {
				n, rerr := uni.Read(buf[total:])
				total += n
				if rerr != nil {
					break
				}
			}
			if total >= CursorWireHeaderLen && buf[0] == WireMagicCursor {
				if cf, err := DecodeCursorFrame(buf[:total]); err == nil {
					wtCursorCh <- cf
				}
			}
		}
	}()

	select {
	case wtCur := <-wtCursorCh:
		if wtCur.Hash != wantHash1 || wtCur.W != 16 || wtCur.H != 16 {
			t.Fatalf("WebTransport viewer received wrong cached cursor: %+v", wtCur)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("WebTransport viewer did not receive cached 0x09 cursor on join")
	}

	// 4. Transition cursor to shape 2 -> all connected WS and WT viewers receive updated 0x09 packet!
	wantHash2 := HashCursorRGBA(shape2.RGBA)
	prov.SetSample(shape2)

	c1Next := readWSCursorPacket(t, ws1, 2*time.Second)
	if c1Next.Hash != wantHash2 || c1Next.W != 24 || c1Next.H != 24 || c1Next.HotX != 6 || c1Next.HotY != 8 {
		t.Fatalf("ws1 did not receive shape 2 transition: %+v", c1Next)
	}
	c2Next := readWSCursorPacket(t, ws2, 2*time.Second)
	if c2Next.Hash != wantHash2 {
		t.Fatalf("ws2 did not receive shape 2 transition: %+v", c2Next)
	}
	select {
	case wtCur2 := <-wtCursorCh:
		if wtCur2.Hash != wantHash2 || wtCur2.W != 24 || wtCur2.H != 24 {
			t.Fatalf("WebTransport viewer received wrong shape 2 cursor: %+v", wtCur2)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("WebTransport viewer did not receive shape 2 cursor transition")
	}

	// /api/stats must reflect the new cursorHash.
	resp2, err := http.Get(httpSrv.URL + "/api/stats")
	if err != nil {
		t.Fatalf("GET /api/stats (2): %v", err)
	}
	var st2 V8Stats
	_ = json.NewDecoder(resp2.Body).Decode(&st2)
	resp2.Body.Close()
	if st2.CursorHash != wantHash2 {
		t.Fatalf("/api/stats updated cursorHash = 0x%x, want 0x%x", st2.CursorHash, wantHash2)
	}

	// 5. Disconnect all viewers -> cursor polling MUST return to 0 polls/sec!
	wtCancel()
	_ = wtConn.CloseWithError(0, "disconnect")
	_ = ws1.Close()
	_ = ws2.Close()

	deadline := time.Now().Add(2 * time.Second)
	for b.viewerCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	beforeIdle := prov.calls.Load()
	time.Sleep(60 * time.Millisecond)
	afterIdle := prov.calls.Load()
	if afterIdle != beforeIdle {
		t.Fatalf("cursor poller kept polling at 0 viewers: before=%d after=%d", beforeIdle, afterIdle)
	}
}

func TestDarwinNSCursorReadOnlySmokeAndSyntheticRender(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only Objective-C NSCursor smoke test")
	}

	// 1. Synthetic CoreGraphics render test: 200x200 premultiplied (64,32,96,128) -> 128x128 straight RGBA8888.
	synth, ok := renderSyntheticDarwinCursorForTest(200, 200, 100.0, 100.0, 50.0, 25.0, 64, 32, 96, 128)
	if !ok {
		t.Fatalf("renderSyntheticDarwinCursorForTest returned ok=false")
	}
	if synth.W != 128 || synth.H != 128 || synth.HotX != 64 || synth.HotY != 32 {
		t.Fatalf("unexpected synthetic cursor dims/hot: %dx%d hot=(%d,%d)", synth.W, synth.H, synth.HotX, synth.HotY)
	}
	if len(synth.RGBA) != 128*128*4 {
		t.Fatalf("unexpected synthetic RGBA len=%d, want %d", len(synth.RGBA), 128*128*4)
	}
	// Check straight unpremultiplied values (tolerance +/- 2 for CoreGraphics sRGB resampling).
	gotR, gotG, gotB, gotA := int(synth.RGBA[0]), int(synth.RGBA[1]), int(synth.RGBA[2]), int(synth.RGBA[3])
	diff := func(a, b int) int {
		if a > b {
			return a - b
		}
		return b - a
	}
	if diff(gotR, 128) > 2 || diff(gotG, 64) > 2 || diff(gotB, 191) > 2 || diff(gotA, 128) > 2 {
		t.Fatalf("unpremultiplied RGBA mismatch: got (%d,%d,%d,%d) want ~(128,64,191,128)", gotR, gotG, gotB, gotA)
	}

	// 2. Read-only live NSCursor.currentSystemCursor capture smoke test (never hides/moves cursor!).
	plane := NewCursorPlane()
	defer plane.Close()
	if !plane.Available() {
		t.Fatalf("expected macOS CursorPlane Available() == true")
	}

	pkt, changed, err := plane.Poll()
	if err != nil {
		t.Fatalf("macOS read-only CursorPlane.Poll() error: %v", err)
	}
	if !changed || len(pkt) < CursorWireHeaderLen {
		t.Fatalf("macOS read-only CursorPlane.Poll() returned changed=%v len=%d", changed, len(pkt))
	}
	cf, err := DecodeCursorFrame(pkt)
	if err != nil {
		t.Fatalf("DecodeCursorFrame(macOS cursor) failed: %v", err)
	}
	if cf.W == 0 || cf.H == 0 || cf.W > CursorCaptureMaxDim || cf.H > CursorCaptureMaxDim {
		t.Fatalf("macOS cursor dims out of <=128x128 bounds: %dx%d", cf.W, cf.H)
	}
	if cf.HotX >= cf.W || cf.HotY >= cf.H {
		t.Fatalf("macOS cursor hotspot out of bounds: (%d,%d) in %dx%d", cf.HotX, cf.HotY, cf.W, cf.H)
	}
	if cf.Hash != HashCursorRGBA(cf.RGBA) {
		t.Fatalf("macOS cursor hash mismatch: 0x%x != 0x%x", cf.Hash, HashCursorRGBA(cf.RGBA))
	}
	t.Logf("macOS read-only NSCursor capture OK: %dx%d hot=(%d,%d) hash=0x%08x bytes=%d", cf.W, cf.H, cf.HotX, cf.HotY, cf.Hash, len(pkt))
}

func TestBroadcaster_HideRemoteCursorFlagInStats(t *testing.T) {
	bDefault := NewV8Broadcaster(BroadcasterConfig{
		Width:             640,
		Height:            360,
		FPS:               30,
		Codec:             CodecTypeH264,
		CursorProvider:    NewDemoCursorProvider(),
		ClipboardProvider: NewMemoryClipboard(),
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer bDefault.Close()
	if bDefault.Stats().HideRemoteCursor {
		t.Fatalf("expected default HideRemoteCursor=false")
	}

	bHidden := NewV8Broadcaster(BroadcasterConfig{
		Width:             640,
		Height:            360,
		FPS:               30,
		Codec:             CodecTypeH264,
		HideRemoteCursor:  true,
		CursorProvider:    NewDemoCursorProvider(),
		ClipboardProvider: NewMemoryClipboard(),
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer bHidden.Close()
	if !bHidden.Stats().HideRemoteCursor {
		t.Fatalf("expected HideRemoteCursor=true in Stats()")
	}
}
