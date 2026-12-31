package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
)

func TestGenerateAuthTokenAndVerify(t *testing.T) {
	t1, err := GenerateAuthToken()
	if err != nil {
		t.Fatalf("GenerateAuthToken error: %v", err)
	}
	t2, err := GenerateAuthToken()
	if err != nil {
		t.Fatalf("GenerateAuthToken second call error: %v", err)
	}
	if len(t1) != 32 || len(t2) != 32 {
		t.Fatalf("expected 32-char URL-safe tokens, got %d and %d", len(t1), len(t2))
	}
	if t1 == t2 {
		t.Fatalf("expected distinct random tokens, got identical %q", t1)
	}
	for _, c := range t1 {
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			t.Fatalf("token contains non-URL-safe char %q in %q", c, t1)
		}
	}

	auth := NewTokenAuth(t1)
	if !auth.Enabled() || !auth.Verify(t1) {
		t.Fatal("expected auth enabled and matching token verified")
	}
	if auth.Verify("") || auth.Verify(t2) || auth.Verify(t1[:31]) || auth.Verify(t1+"x") {
		t.Fatal("expected mismatched/empty/truncated tokens to fail verification")
	}

	disabled := NewTokenAuth("")
	if disabled.Enabled() || !disabled.Verify("") || !disabled.Verify("anything") {
		t.Fatal("disabled TokenAuth should allow all requests")
	}

	if got := FormatAccessURL("0.0.0.0:18774", "abc123"); got != "http://127.0.0.1:18774/?token=abc123" {
		t.Fatalf("FormatAccessURL = %q, want http://127.0.0.1:18774/?token=abc123", got)
	}
	if got := FormatAccessURL("127.0.0.1:19000", ""); got != "http://127.0.0.1:19000/" {
		t.Fatalf("FormatAccessURL(no-auth) = %q, want http://127.0.0.1:19000/", got)
	}
}

func TestTokenAuthHTTPProtectedRoutesAndCookieFlow(t *testing.T) {
	b := NewV8Broadcaster(":99", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()
	b.clipMu.Lock()
	b.setClipFn = func(_, _ string) error { return nil }
	b.getClipFn = func(_ string) (string, error) { return "", nil }
	b.clipMu.Unlock()

	secret := "test-secret-token-32-chars-01234"
	auth := NewTokenAuth(secret)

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

	mux := newHTTPMux(b, nil, nil, nil, ":99", "/bin/true", wtSrv)
	srv := httptest.NewServer(auth.Wrap(mux))
	defer srv.Close()

	// 1. /health is ALWAYS open and returns minimal {"ok":true}.
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	var health map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		resp.Body.Close()
		t.Fatalf("decode /health: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || health["ok"] != true {
		t.Fatalf("/health = %d %+v, want 200 {ok:true}", resp.StatusCode, health)
	}

	// 2. Public static viewer SDK assets are served without auth (for cross-origin <iframe> embeds),
	// while all sensitive routes reject unauthenticated requests with 401.
	publicAssets := []string{
		"/pulse-video-worker.js",
		"/pulse-video-client.js",
		"/pulse-audio-worklet.js",
		"/pulse-fec.wasm",
	}
	for _, p := range publicAssets {
		r, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatalf("unauth GET public asset %s: %v", p, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("unauth GET public asset %s = %d, want 200", p, r.StatusCode)
		}
	}

	protectedPaths := []string{
		"/",
		"/wt-info",
		"/wt-cert-hash",
		"/wt-punch",
		"/wait?change&since=99&timeout=5",
		"/api/stats",
		"/stats",
		"/clipboard",
	}
	for _, p := range protectedPaths {
		r, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatalf("unauth GET %s: %v", p, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth GET %s = %d, want 401", p, r.StatusCode)
		}
	}

	// Wrong token also gets 401.
	badResp, err := http.Get(srv.URL + "/api/stats?token=wrong-token")
	if err != nil {
		t.Fatalf("wrong token GET: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token GET = %d, want 401", badResp.StatusCode)
	}

	// Unauthenticated /ws upgrade rejected with 401.
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	if _, wsResp, wsErr := websocket.DefaultDialer.Dial(wsBase, nil); wsErr == nil {
		t.Fatal("expected unauthenticated /ws dial to fail")
	} else if wsResp != nil && wsResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /ws status = %d, want 401", wsResp.StatusCode)
	}

	// 3. Query param ?token=... authenticates `/` and sets HttpOnly; SameSite=Lax pulse_token cookie.
	rootResp, err := http.Get(srv.URL + "/?token=" + secret)
	if err != nil {
		t.Fatalf("GET /?token=...: %v", err)
	}
	rootResp.Body.Close()
	if rootResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /?token=... = %d, want 200", rootResp.StatusCode)
	}
	var sessionCookie *http.Cookie
	for _, c := range rootResp.Cookies() {
		if c.Name == AuthCookieName {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatalf("expected %s Set-Cookie header on /?token=...", AuthCookieName)
	}
	if sessionCookie.Value != secret || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected cookie attributes: %+v", sessionCookie)
	}

	// 4. Subsequent subresources + /wt-info + /api/stats + /clipboard + /ws work with the cookie!
	for _, p := range []string{"/pulse-video-worker.js", "/pulse-fec.wasm", "/wt-info", "/api/stats", "/clipboard"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+p, nil)
		req.AddCookie(sessionCookie)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("cookie GET %s: %v", p, err)
		}
		if p == "/wt-info" {
			var info WebTransportCertHashResponse
			if err := json.NewDecoder(res.Body).Decode(&info); err != nil {
				res.Body.Close()
				t.Fatalf("decode /wt-info: %v", err)
			}
			if !strings.Contains(info.URL, "token="+secret) {
				res.Body.Close()
				t.Fatalf("/wt-info URL %q missing ?token= for cross-port WebTransport", info.URL)
			}
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("cookie GET %s = %d, want 200", p, res.StatusCode)
		}
	}

	// 5. Authorization: Bearer header works for /api/stats and POST /clipboard.
	postReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/clipboard", strings.NewReader(`{"text":"bearer-clip"}`))
	postReq.Header.Set("Authorization", "Bearer "+secret)
	postRes, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatalf("bearer POST /clipboard: %v", err)
	}
	postRes.Body.Close()
	if postRes.StatusCode != http.StatusOK {
		t.Fatalf("bearer POST /clipboard = %d, want 200", postRes.StatusCode)
	}

	getClipReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/clipboard", nil)
	getClipReq.Header.Set("Authorization", "Bearer "+secret)
	getClipRes, err := http.DefaultClient.Do(getClipReq)
	if err != nil {
		t.Fatalf("bearer GET /clipboard: %v", err)
	}
	var clipBody map[string]string
	_ = json.NewDecoder(getClipRes.Body).Decode(&clipBody)
	getClipRes.Body.Close()
	if getClipRes.StatusCode != http.StatusOK || clipBody["text"] != "bearer-clip" {
		t.Fatalf("GET /clipboard = %d %+v, want bearer-clip", getClipRes.StatusCode, clipBody)
	}

	// 6. Authenticated /ws via cookie succeeds and delivers hello.
	wsHdr := http.Header{}
	wsHdr.Set("Cookie", sessionCookie.Name+"="+sessionCookie.Value)
	conn, _, err := websocket.DefaultDialer.Dial(wsBase, wsHdr)
	if err != nil {
		t.Fatalf("authenticated /ws dial failed: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, helloRaw, err := conn.ReadMessage()
	if err != nil || !bytes.Contains(helloRaw, []byte(`"t":"hello"`)) {
		t.Fatalf("expected hello over authed /ws, got %q err=%v", string(helloRaw), err)
	}
	_ = conn.Close()

	// 7. Live HTTP/3 WebTransport `/wt` rejects unauthenticated dial and accepts ?token=<secret>!
	expectedHash, _ := base64.StdEncoding.DecodeString(wtSrv.CertHashSHA256Base64())
	makeDialer := func() *webtransport.Dialer {
		return &webtransport.Dialer{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
				NextProtos:         []string{http3.NextProtoH3},
				MinVersion:         tls.VersionTLS13,
				VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
					if len(rawCerts) == 0 {
						return errors.New("no cert")
					}
					sum := sha256.Sum256(rawCerts[0])
					if !bytes.Equal(sum[:], expectedHash) {
						return errors.New("hash mismatch")
					}
					return nil
				},
			},
			QUICConfig: &quic.Config{EnableDatagrams: true, EnableStreamResetPartialDelivery: true},
		}
	}

	dBad := makeDialer()
	defer dBad.Close()
	ctxBad, cancelBad := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelBad()
	rspBad, badSess, badErr := dBad.Dial(ctxBad, wtSrv.URL("127.0.0.1"), nil)
	if badErr == nil {
		_ = badSess.CloseWithError(0, "unexpected")
		t.Fatal("expected unauthenticated WebTransport /wt dial to fail")
	}
	if rspBad != nil && rspBad.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /wt HTTP status = %d, want 401", rspBad.StatusCode)
	}

	dGood, goodSess := dialV8WebTransportWithPinnedHash(t, auth.AppendTokenQuery(wtSrv.URL("127.0.0.1")), wtSrv.CertHashSHA256Base64())
	defer dGood.Close()
	ctxGood, cancelGood := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelGood()
	ctrlStr, err := goodSess.AcceptStream(ctxGood)
	if err != nil {
		_ = goodSess.CloseWithError(0, "fail")
		t.Fatalf("authed WebTransport AcceptStream failed: %v", err)
	}
	_ = ctrlStr.Close()
	_ = goodSess.CloseWithError(0, "done")
	deadline := time.Now().Add(2 * time.Second)
	for wtSrv.SessionCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}
