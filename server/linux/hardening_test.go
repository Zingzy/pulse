package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jezek/xgb/xproto"
)

func TestOpen1_KeyframeForceAndBareKFBypassIntraRefreshDeadlock(t *testing.T) {
	b := NewV8Broadcaster(":999", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()
	b.SetIntraRefresh(true)

	// 1. WebSocket path: bare {t:"kf"} and {t:"kf", force:true, acked_fid:5} MUST trigger true IDR,
	// while {t:"kf", force:false, acked_fid:5} routes to RequestRecovery.
	mux := newHTTPMux(b, nil, nil, nil, ":999", "/bin/true")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read ws hello: %v", err)
	}

	deadline := time.Now().Add(1 * time.Second)
	for b.viewerCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Clear initial connect forceIDR and verify bare {t:"kf"} sets forceIDR without incrementing recoveryCount.
	b.forceIDR.Store(false)
	recBefore := b.RecoveryCount()
	if err := conn.WriteJSON(map[string]any{"t": "kf"}); err != nil {
		t.Fatalf("write bare kf: %v", err)
	}
	deadline = time.Now().Add(1 * time.Second)
	for !b.forceIDR.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !b.forceIDR.Load() {
		t.Fatalf("WS bare {t:kf} must request true IDR (forceIDR=true)")
	}
	if b.RecoveryCount() != recBefore {
		t.Fatalf("WS bare {t:kf} routed to intra-refresh recovery (%d -> %d)", recBefore, b.RecoveryCount())
	}

	// {t:"kf", force:true, acked_fid:7} must also request true IDR.
	b.forceIDR.Store(false)
	if err := conn.WriteJSON(map[string]any{"t": "kf", "force": true, "acked_fid": 7}); err != nil {
		t.Fatalf("write forced kf: %v", err)
	}
	deadline = time.Now().Add(1 * time.Second)
	for !b.forceIDR.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !b.forceIDR.Load() {
		t.Fatalf("WS {t:kf, force:true, acked_fid:7} must request true IDR")
	}
	if b.RecoveryCount() != recBefore {
		t.Fatalf("WS forced kf routed to intra-refresh recovery (%d -> %d)", recBefore, b.RecoveryCount())
	}

	// {t:"kf", force:false, acked_fid:7} routes to intra-refresh recovery.
	b.forceIDR.Store(false)
	if err := conn.WriteJSON(map[string]any{"t": "kf", "force": false, "acked_fid": 7}); err != nil {
		t.Fatalf("write recovery kf: %v", err)
	}
	deadline = time.Now().Add(1 * time.Second)
	for b.RecoveryCount() <= recBefore && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if b.RecoveryCount() != recBefore+1 {
		t.Fatalf("WS {t:kf, force:false, acked_fid:7} expected recoveryCount=%d, got %d", recBefore+1, b.RecoveryCount())
	}

	// 2. WebTransport QUIC path: same contract over real QUIC bidi control stream!
	wtSrv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:  "127.0.0.1:0",
		AdaptiveFEC: BoolPtr(true),
		Host:        b,
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := wtSrv.Start(); err != nil {
		t.Fatalf("wtSrv.Start: %v", err)
	}
	defer func() { _ = wtSrv.Close() }()

	dialer, clientSess := dialV8WebTransportWithPinnedHash(t, wtSrv.URL("127.0.0.1"), wtSrv.CertHashSHA256Base64())
	defer dialer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ctrlStream, err := clientSess.AcceptStream(ctx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "accept failed")
		t.Fatalf("AcceptStream: %v", err)
	}
	defer func() {
		_ = ctrlStream.Close()
		_ = clientSess.CloseWithError(0, "done")
		dl := time.Now().Add(2 * time.Second)
		for wtSrv.SessionCount() > 0 && time.Now().Before(dl) {
			time.Sleep(5 * time.Millisecond)
		}
	}()

	reader := bufio.NewReader(ctrlStream)
	if _, err := reader.ReadBytes('\n'); err != nil {
		t.Fatalf("read wt hello: %v", err)
	}

	// Bare {t:"kf"} over QUIC -> true IDR.
	b.forceIDR.Store(false)
	recBefore = b.RecoveryCount()
	if _, err := ctrlStream.Write([]byte(`{"t":"kf"}` + "\n")); err != nil {
		t.Fatalf("write wt bare kf: %v", err)
	}
	deadline = time.Now().Add(1 * time.Second)
	for !b.forceIDR.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !b.forceIDR.Load() || b.RecoveryCount() != recBefore {
		t.Fatalf("WT bare {t:kf}: forceIDR=%v rec=%d want true/%d", b.forceIDR.Load(), b.RecoveryCount(), recBefore)
	}

	// {t:"kf", force:true, acked_fid:9} over QUIC -> true IDR.
	b.forceIDR.Store(false)
	if _, err := ctrlStream.Write([]byte(`{"t":"kf","force":true,"acked_fid":9}` + "\n")); err != nil {
		t.Fatalf("write wt forced kf: %v", err)
	}
	deadline = time.Now().Add(1 * time.Second)
	for !b.forceIDR.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !b.forceIDR.Load() || b.RecoveryCount() != recBefore {
		t.Fatalf("WT forced {t:kf}: forceIDR=%v rec=%d want true/%d", b.forceIDR.Load(), b.RecoveryCount(), recBefore)
	}

	// {t:"kf", force:false, acked_fid:9} over QUIC -> RequestRecovery.
	b.forceIDR.Store(false)
	if _, err := ctrlStream.Write([]byte(`{"t":"kf","force":false,"acked_fid":9}` + "\n")); err != nil {
		t.Fatalf("write wt recovery kf: %v", err)
	}
	deadline = time.Now().Add(1 * time.Second)
	for b.RecoveryCount() <= recBefore && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if b.RecoveryCount() != recBefore+1 {
		t.Fatalf("WT recovery kf expected recoveryCount=%d, got %d", recBefore+1, b.RecoveryCount())
	}
}

func TestOpen3_WebTransportPingRepliesPongImmediately(t *testing.T) {
	b := NewV8Broadcaster(":999", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()

	wtSrv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr: "127.0.0.1:0",
		Host:       b,
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := wtSrv.Start(); err != nil {
		t.Fatalf("wtSrv.Start: %v", err)
	}
	defer func() { _ = wtSrv.Close() }()

	dialer, clientSess := dialV8WebTransportWithPinnedHash(t, wtSrv.URL("127.0.0.1"), wtSrv.CertHashSHA256Base64())
	defer dialer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	ctrlStream, err := clientSess.AcceptStream(ctx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "accept failed")
		t.Fatalf("AcceptStream: %v", err)
	}
	defer func() {
		_ = ctrlStream.Close()
		_ = clientSess.CloseWithError(0, "done")
		dl := time.Now().Add(2 * time.Second)
		for wtSrv.SessionCount() > 0 && time.Now().Before(dl) {
			time.Sleep(5 * time.Millisecond)
		}
	}()

	reader := bufio.NewReader(ctrlStream)
	helloLine, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read wt hello: %v", err)
	}
	var wtHello WebTransportV8HelloMessage
	if err := json.Unmarshal(bytes.TrimSpace(helloLine), &wtHello); err != nil {
		t.Fatalf("unmarshal wt hello: %v", err)
	}
	if wtHello.Chroma != Chroma444 || !wtHello.AllowInput {
		t.Fatalf("WT hello missing canonical Div-8 fields: %+v", wtHello)
	}

	if _, err := ctrlStream.Write([]byte(`{"t":"ping","ts":12345.75}` + "\n")); err != nil {
		t.Fatalf("write wt ping: %v", err)
	}

	_ = ctrlStream.SetReadDeadline(time.Now().Add(2 * time.Second))
	pongLine, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read wt pong: %v", err)
	}
	var pong wsPongMessage
	if err := json.Unmarshal(bytes.TrimSpace(pongLine), &pong); err != nil {
		t.Fatalf("unmarshal wt pong: %v (%q)", err, string(pongLine))
	}
	if pong.Type != "pong" || pong.Ts != 12345.75 || !pong.ScrollAck {
		t.Fatalf("unexpected wt pong: %+v (raw=%q)", pong, string(pongLine))
	}
}

func TestOpen2_CrossOriginIframeHTTPSCookiePublicAssetsAndDisabledWT200(t *testing.T) {
	secret := "cross-origin-iframe-secret-12345"
	auth := NewTokenAuth(secret)

	// Verify X-Forwarded-Proto: https produces SameSite=None; Secure cookie, while plain HTTP keeps SameSite=Lax.
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	})
	wrapped := auth.Wrap(inner)

	httpsReq := httptest.NewRequest(http.MethodGet, "http://sandbox.example.com/?token="+secret, nil)
	httpsReq.Header.Set("X-Forwarded-Proto", "https")
	httpsRec := httptest.NewRecorder()
	wrapped.ServeHTTP(httpsRec, httpsReq)
	if httpsRec.Code != http.StatusOK {
		t.Fatalf("HTTPS ?token status = %d, want 200", httpsRec.Code)
	}
	cookies := httpsRec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected 1 cookie on HTTPS ?token, got %d", len(cookies))
	}
	if !cookies[0].Secure || cookies[0].SameSite != http.SameSiteNoneMode || !cookies[0].HttpOnly {
		t.Fatalf("expected Secure; SameSite=None; HttpOnly cookie under X-Forwarded-Proto: https, got %+v", cookies[0])
	}

	httpReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18774/?token="+secret, nil)
	httpRec := httptest.NewRecorder()
	wrapped.ServeHTTP(httpRec, httpReq)
	httpCookies := httpRec.Result().Cookies()
	if len(httpCookies) != 1 || httpCookies[0].Secure || httpCookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected SameSite=Lax; Secure=false on plain HTTP, got %+v", httpCookies)
	}

	// Verify all 5 public viewer SDK assets bypass auth on GET (even without cookie or token).
	for _, asset := range []string{
		"/pulse-video-client.js",
		"/pulse-video-worker.js",
		"/pulse-audio-worklet.js",
		"/pulse-viewer.js",
		"/pulse-fec.wasm",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://sandbox.example.com"+asset, nil)
		rec := httptest.NewRecorder()
		wrapped.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("unauthenticated GET %s = %d, want 200", asset, rec.Code)
		}
	}

	// Verify disabled WebTransport returns HTTP 200 {"ok":false,"disabled":true} on BOTH /wt-cert-hash and /wt-info!
	b := NewV8Broadcaster(":999", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()
	mux := newHTTPMux(b, nil, nil, nil, ":999", "/bin/true") // wtServer == nil
	srv := httptest.NewServer(auth.Wrap(mux))
	defer srv.Close()

	for _, ep := range []string{"/wt-cert-hash", "/wt-info"} {
		// Unauthenticated still rejected with 401.
		unauthResp, err := http.Get(srv.URL + ep)
		if err != nil {
			t.Fatalf("unauth GET %s: %v", ep, err)
		}
		unauthResp.Body.Close()
		if unauthResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth GET %s = %d, want 401", ep, unauthResp.StatusCode)
		}

		// Authenticated returns HTTP 200 {"ok":false,"disabled":true} (no noisy 404!).
		resp, err := http.Get(srv.URL + ep + "?token=" + secret)
		if err != nil {
			t.Fatalf("authed GET %s: %v", ep, err)
		}
		var payload map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			resp.Body.Close()
			t.Fatalf("decode %s: %v", ep, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("disabled %s status = %d, want 200", ep, resp.StatusCode)
		}
		if payload["ok"] != false || payload["disabled"] != true {
			t.Fatalf("disabled %s payload = %+v, want {ok:false disabled:true}", ep, payload)
		}
	}
}

func TestOpen4AndDiv8_Chroma420NegotiationRestoreAndHelloParity(t *testing.T) {
	b := NewV8Broadcaster(":999", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()

	// Verify initial canonical HelloMessage parity (Div-8).
	initHello := b.BuildHello()
	if initHello.Codec != CodecHigh444 || initHello.Profile != ProfileHigh444 ||
		initHello.Chroma != Chroma444 || !initHello.AllowInput || initHello.Audio {
		t.Fatalf("unexpected initial HelloMessage: %+v", initHello)
	}

	// Attaching an active audio broadcaster sets HelloMessage.Audio = true.
	audioSrc := NewSineToneAudioSource(440, 8000, AudioDefaultSampleRate, AudioDefaultChannels, AudioDefaultFrameMs, 10, false)
	ab := NewDesktopAudioBroadcaster(AudioConfig{
		SampleRate: AudioDefaultSampleRate,
		Channels:   AudioDefaultChannels,
		FrameMs:    AudioDefaultFrameMs,
		Source:     audioSrc,
		PTSFunc:    b.MonotonicPtsUs,
	})
	defer ab.Close()
	b.SetAudioBroadcaster(ab)
	if !b.BuildHello().Audio {
		t.Fatalf("expected HelloMessage.Audio=true when available audio broadcaster is attached")
	}

	mux := newHTTPMux(b, nil, nil, nil, ":999", "/bin/true")
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

	// Connect viewer 1 (4:4:4 capable, e.g. Chrome) and viewer 2 (4:2:0 only, e.g. Safari/Firefox).
	c1, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer c1.Close()

	c2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}

	// Consume initial hellos on both viewers.
	for idx, c := range []*websocket.Conn{c1, c2} {
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, raw, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read initial hello c%d: %v", idx+1, err)
		}
		var h HelloMessage
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatalf("unmarshal initial hello c%d: %v", idx+1, err)
		}
		if h.Codec != CodecHigh444 || h.Chroma != Chroma444 || !h.AllowInput || !h.Audio {
			t.Fatalf("c%d initial hello mismatch: %+v", idx+1, h)
		}
	}

	// Viewer 2 sends {t:"caps", h264_444:false} -> broadcaster switches to 4:2:0 (avc1.640028),
	// sets forceIDR, and re-broadcasts updated hello to BOTH connected viewers!
	b.forceIDR.Store(false)
	if err := c2.WriteJSON(map[string]any{"t": "caps", "h264_444": false}); err != nil {
		t.Fatalf("write c2 caps: %v", err)
	}

	for idx, c := range []*websocket.Conn{c1, c2} {
		_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, raw, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read updated 420 hello on c%d: %v", idx+1, err)
		}
		var h HelloMessage
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatalf("unmarshal 420 hello on c%d: %v", idx+1, err)
		}
		if h.Type != "hello" || h.Codec != CodecHigh420 || h.Profile != ProfileHigh420 || h.Chroma != Chroma420 {
			t.Fatalf("c%d expected 4:2:0 hello (avc1.640028/high/420), got %+v", idx+1, h)
		}
	}
	if b.Chroma444() || b.Chroma() != Chroma420 || !b.forceIDR.Load() {
		t.Fatalf("broadcaster not switched to 4:2:0 + IDR: chroma444=%v chroma=%q forceIDR=%v", b.Chroma444(), b.Chroma(), b.forceIDR.Load())
	}

	// Disconnect viewer 2 -> broadcaster restores 4:4:4 (avc1.F40028) and re-broadcasts updated hello to viewer 1!
	b.forceIDR.Store(false)
	_ = c2.Close()

	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, rawRestored, err := c1.ReadMessage()
	if err != nil {
		t.Fatalf("read restored 444 hello on c1: %v", err)
	}
	var hRestored HelloMessage
	if err := json.Unmarshal(rawRestored, &hRestored); err != nil {
		t.Fatalf("unmarshal restored hello: %v", err)
	}
	if hRestored.Type != "hello" || hRestored.Codec != CodecHigh444 || hRestored.Profile != ProfileHigh444 || hRestored.Chroma != Chroma444 {
		t.Fatalf("expected restored 4:4:4 hello on c1, got %+v", hRestored)
	}
	if !b.Chroma444() || b.Chroma() != Chroma444 || !b.forceIDR.Load() {
		t.Fatalf("broadcaster did not restore 4:4:4 cleanly: chroma444=%v forceIDR=%v", b.Chroma444(), b.forceIDR.Load())
	}

	// Verify explicit SetChromaMode("420") locks to 4:2:0 even with zero 4:2:0-only clients.
	b.SetChromaMode("420")
	if b.Chroma444() || b.BuildHello().Codec != CodecHigh420 {
		t.Fatalf("SetChromaMode(420) failed: %+v", b.BuildHello())
	}
}

func TestOpen6_HideRemoteCursorDefaultsTrue(t *testing.T) {
	if !HideRemoteCursorFlag() {
		t.Fatalf("HideRemoteCursorFlag() = false, want true by default to prevent double mouse cursor")
	}
	var out, errBuf bytes.Buffer
	if rc := dispatchCLI([]string{"serve", "--help"}, &out, &errBuf); rc != 0 {
		t.Fatalf("serve --help exit=%d", rc)
	}
	help := errBuf.String()
	if !strings.Contains(help, "-chroma") {
		t.Fatalf("serve --help missing -chroma flag:\n%s", help)
	}
	if !strings.Contains(help, "-hide-remote-cursor") || !strings.Contains(help, "default true") {
		t.Fatalf("serve --help expected -hide-remote-cursor default true:\n%s", help)
	}
}

func TestPartial1_FlowControllerStalledViewerIsolationAndPauseResume(t *testing.T) {
	fc := NewFlowController()
	t0 := time.Now()

	// Two ACK-capable viewers: viewer 1 (healthy) and viewer 2 (will stall).
	fc.OnFrameSent(1, 1, 1, 3000, t0)
	fc.OnFrameAck(1, 1, 1, t0.Add(20*time.Millisecond))
	fc.OnFrameSent(2, 1, 1, 3000, t0)
	fc.OnFrameAck(2, 1, 1, t0.Add(20*time.Millisecond))

	// Viewer 2 stops ACKing after t0+20ms while viewer 1 keeps ACKing smoothly up to t0+1400ms.
	for step := uint32(2); step <= 20; step++ {
		sent := t0.Add(time.Duration(step) * 70 * time.Millisecond)
		fc.OnFrameSent(1, 1, step, 3000, sent)
		fc.OnFrameAck(1, 1, step, sent.Add(20*time.Millisecond))
		fc.OnFrameSent(2, 1, step, 3000, sent)
	}

	// At t0+1450ms: viewer 2's lastAckAt is 1430ms old (>1200ms) with 19 inflight frames,
	// while viewer 1 ACKed 30ms ago (<=1200ms). Viewer 2 MUST NOT gate FlowOK or raise CRF!
	checkAt := t0.Add(1450 * time.Millisecond)
	if !fc.FlowOK(checkAt, 16.667) {
		t.Fatalf("stalled viewer (>1200ms no ACK) must NOT gate FlowOK while healthy viewer is active")
	}
	if delta := fc.EffectiveCRFDelta(checkAt); delta != 0 {
		t.Fatalf("stalled viewer must NOT raise EffectiveCRFDelta while healthy viewer is active, got %.2f", delta)
	}

	// Explicit {t:"pause"} / SetClientPaused(3, true) immediately excludes viewer 3 even within 1200ms!
	fc.OnFrameSent(3, 1, 1, 3000, checkAt)
	fc.OnFrameAck(3, 1, 1, checkAt.Add(20*time.Millisecond))
	for i := uint32(2); i <= 10; i++ {
		fc.OnFrameSent(3, 1, i, 5000, checkAt.Add(30*time.Millisecond+time.Duration(i)*16*time.Millisecond))
	}
	if fc.FlowOK(checkAt.Add(300*time.Millisecond), 16.667) {
		t.Fatalf("active unpaused congested viewer 3 should gate FlowOK before pause")
	}

	fc.SetClientPaused(3, true)
	if !fc.FlowOK(checkAt.Add(310*time.Millisecond), 16.667) {
		t.Fatalf("paused viewer 3 must NOT gate FlowOK")
	}
	if delta := fc.EffectiveCRFDelta(checkAt.Add(320 * time.Millisecond)); delta != 0 {
		t.Fatalf("paused viewer 3 must NOT raise EffectiveCRFDelta, got %.2f", delta)
	}

	// Wire-level {t:"pause"} and {t:"resume"} via WebSocket.
	b := NewV8Broadcaster(":999", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()
	mux := newHTTPMux(b, nil, nil, nil, ":999", "/bin/true")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, _ = conn.ReadMessage() // hello

	// Send pause then resume -> resume must request a fresh IDR keyframe.
	b.forceIDR.Store(false)
	if err := conn.WriteJSON(map[string]any{"t": "pause"}); err != nil {
		t.Fatalf("write pause: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if b.forceIDR.Load() {
		t.Fatalf("pause should not force IDR")
	}
	if err := conn.WriteJSON(map[string]any{"t": "resume"}); err != nil {
		t.Fatalf("write resume: %v", err)
	}
	deadline := time.Now().Add(1 * time.Second)
	for !b.forceIDR.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !b.forceIDR.Load() {
		t.Fatalf("resume must request immediate IDR keyframe")
	}
}

func TestPartial3Open7Open9_ReleaseAllHeldKeysResponsiveWheelAndSyncPaste(t *testing.T) {
	// 1. Open-7: Responsive X11 fallback wheel (12px step + immediate first tick on fresh |dy| >= 4).
	var acc fallbackWheelAccumulator
	t0 := time.Now()

	// Fresh short 2-finger trackpad flick (dy = 4.0 px) triggers immediate 1 tick!
	sx, sy := acc.Step(0, 4.0, t0)
	if sx != 0 || sy != 1 {
		t.Fatalf("fresh short flick (dy=4.0) = (%d,%d), want (0,1)", sx, sy)
	}
	// Continuous scroll accumulates at 12.0 px per detent (not 18.0 px).
	sx, sy = acc.Step(0, 6.0, t0.Add(16*time.Millisecond))
	if sy != 0 {
		t.Fatalf("6px mid-gesture expected 0 steps, got %d", sy)
	}
	sx, sy = acc.Step(0, 6.0, t0.Add(32*time.Millisecond))
	if sy != 1 {
		t.Fatalf("12px cumulative mid-gesture expected 1 step, got %d", sy)
	}
	// Direction reversal with |dy| >= 4 immediately ticks in the opposite direction!
	sx, sy = acc.Step(0, -4.5, t0.Add(48*time.Millisecond))
	if sy != -1 {
		t.Fatalf("direction reversal flick (dy=-4.5) expected -1 step, got %d", sy)
	}

	// 2. Partial-3: ReleaseAll() releases arbitrary held keysyms + standard modifiers + mouse buttons 1..3.
	type fakeEv struct {
		evType byte
		detail byte
	}
	var evMu sync.Mutex
	var events []fakeEv
	inj := &XInputInjector{
		display:     ":99",
		width:       1920,
		height:      1080,
		heldKeysyms: make(map[uint32]struct{}),
		shiftKeycode: 50,
		ctrlKeycode:  37,
		keymap: map[xproto.Keysym]keyMappingEntry{
			'a':    {code: 38, shift: false},
			'1':    {code: 10, shift: false},
			'!':    {code: 10, shift: true},
			'v':    {code: 55, shift: false},
			0xff0d: {code: 36, shift: false}, // Return
			0xffe1: {code: 50, shift: false}, // Shift_L
			0xffe3: {code: 37, shift: false}, // Control_L
		},
		fakeInputFn: func(evType byte, detail byte, _, _ int16) {
			evMu.Lock()
			events = append(events, fakeEv{evType: evType, detail: detail})
			evMu.Unlock()
		},
	}

	// Hold arbitrary non-modifier keys ('a', Return) + Shift_L, then call ReleaseAll().
	inj.Key(uint32('a'), true)
	inj.Key(0xff0d, true)
	inj.Key(0xffe1, true)

	evMu.Lock()
	events = nil
	evMu.Unlock()

	inj.ReleaseAll()

	releasedKeys := map[byte]bool{}
	releasedBtns := map[byte]bool{}
	evMu.Lock()
	for _, ev := range events {
		if ev.evType == xproto.KeyRelease {
			releasedKeys[ev.detail] = true
		} else if ev.evType == xproto.ButtonRelease {
			releasedBtns[ev.detail] = true
		}
	}
	evMu.Unlock()

	for _, wantCode := range []byte{38, 36, 50, 37} {
		if !releasedKeys[wantCode] {
			t.Fatalf("ReleaseAll() failed to release keycode %d (released=%+v)", wantCode, releasedKeys)
		}
	}
	for btn := byte(1); btn <= 3; btn++ {
		if !releasedBtns[btn] {
			t.Fatalf("ReleaseAll() failed to release mouse button %d", btn)
		}
	}
	if len(inj.heldKeysyms) != 0 {
		t.Fatalf("expected heldKeysyms cleared after ReleaseAll(), got %+v", inj.heldKeysyms)
	}

	// 3. Open-9: Paste() populates clipboard synchronously BEFORE injecting Ctrl+V.
	var order []string
	inj.pasteClipFn = func(display, text string) error {
		if display != ":99" || text != "hello-sync" {
			t.Fatalf("unexpected pasteClipFn args: display=%q text=%q", display, text)
		}
		time.Sleep(15 * time.Millisecond)
		evMu.Lock()
		order = append(order, "clipboard_populated")
		evMu.Unlock()
		return nil
	}
	inj.fakeInputFn = func(evType byte, detail byte, _, _ int16) {
		evMu.Lock()
		if evType == xproto.KeyPress && detail == 37 {
			order = append(order, "ctrl_down")
		} else if evType == xproto.KeyPress && detail == 55 {
			order = append(order, "v_down")
		}
		evMu.Unlock()
	}

	inj.Paste("hello-sync")

	evMu.Lock()
	gotOrder := append([]string(nil), order...)
	evMu.Unlock()
	if len(gotOrder) < 3 || gotOrder[0] != "clipboard_populated" || gotOrder[1] != "ctrl_down" || gotOrder[2] != "v_down" {
		t.Fatalf("Paste() order = %v, want [clipboard_populated ctrl_down v_down]", gotOrder)
	}
}
