package main

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestResolveTokenAuthModes(t *testing.T) {
	// 1. --no-auth disables auth.
	a, err := ResolveTokenAuth("ignored", true)
	if err != nil {
		t.Fatalf("ResolveTokenAuth(noAuth) error: %v", err)
	}
	if a.Enabled() || a.Source() != "disabled" {
		t.Fatalf("expected disabled auth, got enabled=%v source=%q", a.Enabled(), a.Source())
	}

	// 2. Explicit --token wins over PULSE_TOKEN.
	t.Setenv(AuthTokenEnvVar, "env-secret-token")
	a, err = ResolveTokenAuth("flag-secret-token", false)
	if err != nil {
		t.Fatalf("ResolveTokenAuth(flag) error: %v", err)
	}
	if !a.Enabled() || a.Source() != "flag" || a.Token() != "flag-secret-token" {
		t.Fatalf("unexpected flag auth: enabled=%v source=%q tok=%q", a.Enabled(), a.Source(), a.Token())
	}

	// 3. PULSE_TOKEN used when flag is empty.
	a, err = ResolveTokenAuth("", false)
	if err != nil {
		t.Fatalf("ResolveTokenAuth(env) error: %v", err)
	}
	if !a.Enabled() || a.Source() != "env" || a.Token() != "env-secret-token" {
		t.Fatalf("unexpected env auth: enabled=%v source=%q tok=%q", a.Enabled(), a.Source(), a.Token())
	}

	// 4. Auto-generated 32-char URL-safe token when both flag and env are empty.
	t.Setenv(AuthTokenEnvVar, "")
	a1, err := ResolveTokenAuth("", false)
	if err != nil {
		t.Fatalf("ResolveTokenAuth(gen1) error: %v", err)
	}
	a2, err := ResolveTokenAuth("", false)
	if err != nil {
		t.Fatalf("ResolveTokenAuth(gen2) error: %v", err)
	}
	if !a1.Enabled() || a1.Source() != "generated" || len(a1.Token()) != 32 {
		t.Fatalf("expected 32-char generated token, got len=%d source=%q", len(a1.Token()), a1.Source())
	}
	if a1.Token() == a2.Token() {
		t.Fatalf("auto-generated tokens collided")
	}
	for _, r := range a1.Token() {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			t.Fatalf("generated token contains non-URL-safe char %q in %q", r, a1.Token())
		}
	}

	// Constant-time checks.
	if !a1.ValidToken(a1.Token()) {
		t.Fatalf("ValidToken rejected exact match")
	}
	if a1.ValidToken(a1.Token() + "x") || a1.ValidToken(a2.Token()) || a1.ValidToken("") {
		t.Fatalf("ValidToken accepted invalid token")
	}
}

func TestHTTPAndWSAuthMatrixAndScrollAck(t *testing.T) {
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:  1280,
		Height: 720,
		FPS:    60,
		Codec:  CodecTypeHEVC,
		Chroma: Chroma444,
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	const secret = "test-pulse-secret-32chars-abcdef"
	auth := NewTokenAuth(secret, "flag")

	wtSrv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr: "127.0.0.1:0",
		Auth:       auth,
		Host:       b,
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := wtSrv.Start(); err != nil {
		t.Fatalf("wtSrv.Start: %v", err)
	}
	defer func() { _ = wtSrv.Close() }()

	recInj := &recordingInputInjector{}
	srv := httptest.NewServer(NewHTTPMux(b, recInj, WithAuth(auth), WithWebTransport(wtSrv)))
	defer srv.Close()

	// Public /health and /healthz must succeed without auth.
	for _, pub := range []string{"/health", "/healthz"} {
		resp, err := http.Get(srv.URL + pub)
		if err != nil {
			t.Fatalf("GET %s failed: %v", pub, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", pub, resp.StatusCode)
		}
	}

	// Public static viewer SDK assets must load without auth (for cross-origin iframe embeds).
	for _, pubAsset := range []string{"/pulse-video-client.js", "/pulse-video-worker.js", "/pulse-viewer.js", "/pulse-audio-worklet.js", "/pulse-fec.wasm"} {
		resp, err := http.Get(srv.URL + pubAsset)
		if err != nil {
			t.Fatalf("GET %s failed: %v", pubAsset, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unauthenticated GET %s status = %d, want 200", pubAsset, resp.StatusCode)
		}
	}

	// Protected routes must return 401 when unauthenticated.
	for _, path := range []string{"/", "/index.html", "/api/stats", "/stats", "/wt-info", "/wt-cert-hash", "/wt-punch", "/clipboard", "/wait", "/api/nonexistent"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated GET %s status = %d, want 401", path, resp.StatusCode)
		}
	}

	// Unauthenticated /ws must reject with 401 before upgrading.
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	if conn, resp, err := websocket.DefaultDialer.Dial(wsBase, nil); err == nil {
		conn.Close()
		t.Fatalf("expected unauthenticated /ws dial to fail")
	} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		code := 0
		if resp != nil {
			code = resp.StatusCode
		}
		t.Fatalf("unauthenticated /ws status = %d, want 401 (err=%v)", code, err)
	}

	// GET /?token=<secret> must return 200 and set HttpOnly; SameSite=Lax pulse_token cookie.
	resp, err := http.Get(srv.URL + "/?token=" + secret)
	if err != nil {
		t.Fatalf("GET /?token failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /?token status = %d, want 200", resp.StatusCode)
	}
	var authCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == AuthCookieName {
			authCookie = c
		}
	}
	if authCookie == nil {
		t.Fatalf("expected %s cookie from /?token=...", AuthCookieName)
	}
	if authCookie.Value != secret || !authCookie.HttpOnly || authCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected cookie attributes: value=%q httpOnly=%v sameSite=%v", authCookie.Value, authCookie.HttpOnly, authCookie.SameSite)
	}

	// Cookie auth succeeds on /api/stats and /wt-info.
	for _, path := range []string{"/api/stats", "/wt-info", "/pulse-fec.wasm"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.AddCookie(authCookie)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("cookie GET %s failed: %v", path, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("cookie GET %s status = %d, want 200", path, r.StatusCode)
		}
	}

	// Authorization: Bearer succeeds on /api/stats and /wt-info.
	bearerReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/stats", nil)
	bearerReq.Header.Set("Authorization", "Bearer "+secret)
	bearerResp, err := http.DefaultClient.Do(bearerReq)
	if err != nil {
		t.Fatalf("bearer GET /api/stats failed: %v", err)
	}
	bearerResp.Body.Close()
	if bearerResp.StatusCode != http.StatusOK {
		t.Fatalf("bearer GET /api/stats status = %d, want 200", bearerResp.StatusCode)
	}

	// Bad ?token= must be rejected with 401 even if a valid cookie is present.
	badQueryReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/stats?token=wrong-token", nil)
	badQueryReq.AddCookie(authCookie)
	badQueryResp, err := http.DefaultClient.Do(badQueryReq)
	if err != nil {
		t.Fatalf("badQuery GET failed: %v", err)
	}
	badQueryResp.Body.Close()
	if badQueryResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad query token with valid cookie status = %d, want 401", badQueryResp.StatusCode)
	}

	// Authenticated /ws via ?token= works and echoes scrollAck for wheel events with scrollSeq.
	conn, _, err := websocket.DefaultDialer.Dial(wsBase+"?token="+secret, nil)
	if err != nil {
		t.Fatalf("authenticated /ws dial failed: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, rawHello, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read hello failed: %v", err)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil || hello.Type != "hello" {
		t.Fatalf("bad hello: %q err=%v", string(rawHello), err)
	}

	if err := conn.WriteJSON(map[string]any{
		"t":         "wp",
		"x":         0.5,
		"y":         0.5,
		"dx":        12,
		"dy":        120,
		"scrollSeq": 7,
	}); err != nil {
		t.Fatalf("write wp failed: %v", err)
	}

	// Read messages until scrollAck arrives (skipping binary 0x06 video frames).
	var gotAck *ScrollAckMessage
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read waiting for scrollAck failed: %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		var ack ScrollAckMessage
		if json.Unmarshal(data, &ack) == nil && ack.Type == "scrollAck" {
			gotAck = &ack
			break
		}
	}
	if gotAck == nil {
		t.Fatalf("did not receive scrollAck over /ws")
	}
	if gotAck.ScrollSeq != 7 || gotAck.ActualDX != 12 || gotAck.ActualDY != 120 {
		t.Fatalf("unexpected scrollAck: %+v", gotAck)
	}
	if gotAck.Moved == nil || !*gotAck.Moved {
		t.Fatalf("expected scrollAck moved=true, got %+v", gotAck)
	}
	if len(gotAck.Rect) != 4 || gotAck.Rect[0] != 0 || gotAck.Rect[1] != 0 || gotAck.Rect[2] != 1280 || gotAck.Rect[3] != 720 {
		t.Fatalf("expected scrollAck rect=[0,0,1280,720], got %+v", gotAck.Rect)
	}
}

func TestAuthHTTPSCookieSameSiteNoneAndDisabledWTCertHash(t *testing.T) {
	const secret = "https-iframe-secret-token-123456"
	auth := NewTokenAuth(secret, "flag")

	// 1. X-Forwarded-Proto: https -> SameSite=None; Secure=true.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://sandbox.example.com/?token="+secret, nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	auth.WrapFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}, true).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("X-Forwarded-Proto https status = %d, want 200", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].SameSite != http.SameSiteNoneMode || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("expected SameSite=None; Secure; HttpOnly over X-Forwarded-Proto=https, got %+v", cookies)
	}

	// 2. Direct TLS (r.TLS != nil) -> SameSite=None; Secure=true.
	recTLS := httptest.NewRecorder()
	reqTLS := httptest.NewRequest(http.MethodGet, "https://sandbox.example.com/?token="+secret, nil)
	reqTLS.TLS = &tls.ConnectionState{}
	auth.WrapFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}, true).ServeHTTP(recTLS, reqTLS)
	cookiesTLS := recTLS.Result().Cookies()
	if len(cookiesTLS) != 1 || cookiesTLS[0].SameSite != http.SameSiteNoneMode || !cookiesTLS[0].Secure {
		t.Fatalf("expected SameSite=None; Secure over direct TLS, got %+v", cookiesTLS)
	}

	// 3. Plain HTTP -> SameSite=Lax; Secure=false.
	recHTTP := httptest.NewRecorder()
	reqHTTP := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/?token="+secret, nil)
	auth.WrapFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}, true).ServeHTTP(recHTTP, reqHTTP)
	cookiesHTTP := recHTTP.Result().Cookies()
	if len(cookiesHTTP) != 1 || cookiesHTTP[0].SameSite != http.SameSiteLaxMode || cookiesHTTP[0].Secure {
		t.Fatalf("expected SameSite=Lax; Secure=false over plain HTTP, got %+v", cookiesHTTP)
	}

	// 4. Disabled WebTransport /wt-cert-hash and /wt-info return HTTP 200 {"ok":false,"disabled":true} (not 404).
	b := NewV8Broadcaster(BroadcasterConfig{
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
	defer b.Close()

	srv := httptest.NewServer(NewHTTPMux(b, &NoopInputInjector{}, WithAuth(auth)))
	defer srv.Close()

	for _, path := range []string{"/wt-cert-hash", "/wt-info"} {
		// Unauthenticated still 401.
		uResp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("unauth GET %s failed: %v", path, err)
		}
		uResp.Body.Close()
		if uResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth GET %s status = %d, want 401", path, uResp.StatusCode)
		}

		// Authenticated returns HTTP 200 {"ok":false,"disabled":true}.
		aResp, err := http.Get(srv.URL + path + "?token=" + secret)
		if err != nil {
			t.Fatalf("auth GET %s failed: %v", path, err)
		}
		var body map[string]any
		err = json.NewDecoder(aResp.Body).Decode(&body)
		aResp.Body.Close()
		if err != nil {
			t.Fatalf("decode %s body: %v", path, err)
		}
		if aResp.StatusCode != http.StatusOK {
			t.Fatalf("disabled %s status = %d, want 200", path, aResp.StatusCode)
		}
		if okVal, _ := body["ok"].(bool); okVal {
			t.Fatalf("disabled %s ok = %v, want false", path, body["ok"])
		}
		if disVal, _ := body["disabled"].(bool); !disVal {
			t.Fatalf("disabled %s disabled = %v, want true (body=%v)", path, body["disabled"], body)
		}
	}
}

func TestCursor0x09WireRoundTrip(t *testing.T) {
	rgba := make([]byte, 16*16*4)
	for i := range rgba {
		rgba[i] = byte((i*37 + 13) & 0xff)
	}
	pkt, err := EncodeCursorFrame(CursorFrame{
		HotX: 3,
		HotY: 5,
		W:    16,
		H:    16,
		RGBA: rgba,
	})
	if err != nil {
		t.Fatalf("EncodeCursorFrame failed: %v", err)
	}
	if len(pkt) != CursorWireHeaderLen+len(rgba) || pkt[0] != WireMagicCursor {
		t.Fatalf("unexpected cursor packet len=%d magic=0x%02x", len(pkt), pkt[0])
	}
	dec, err := DecodeCursorFrame(pkt)
	if err != nil {
		t.Fatalf("DecodeCursorFrame failed: %v", err)
	}
	if dec.HotX != 3 || dec.HotY != 5 || dec.W != 16 || dec.H != 16 || dec.Hash != HashCursorRGBA(rgba) || !bytes.Equal(dec.RGBA, rgba) {
		t.Fatalf("cursor decode mismatch: %+v", dec)
	}
}
