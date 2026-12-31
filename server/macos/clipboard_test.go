package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type countingClipboardProvider struct {
	inner     *MemoryClipboard
	readCalls atomic.Int64
	cntCalls  atomic.Int64
}

func newCountingClipboardProvider() *countingClipboardProvider {
	return &countingClipboardProvider{inner: NewMemoryClipboard()}
}

func (c *countingClipboardProvider) Read() (string, error) {
	c.readCalls.Add(1)
	return c.inner.Read()
}

func (c *countingClipboardProvider) Write(text string) error {
	return c.inner.Write(text)
}

func (c *countingClipboardProvider) ChangeCount() int64 {
	c.cntCalls.Add(1)
	return c.inner.ChangeCount()
}

func TestMemoryClipboardAndClipboardSync(t *testing.T) {
	prov := newCountingClipboardProvider()
	_ = prov.Write("pre-existing-before-seed")

	cs := NewClipboardSync(prov)
	cs.Seed()

	// Unchanged ChangeCount must skip Read() entirely.
	readsBefore := prov.readCalls.Load()
	text, changed, err := cs.Poll()
	if err != nil || changed || text != "" {
		t.Fatalf("Poll after Seed with unchanged count = (%q, %v, %v), want empty/false", text, changed, err)
	}
	if prov.readCalls.Load() != readsBefore {
		t.Fatalf("Poll called Read() even though ChangeCount was unchanged")
	}

	// External host copy bumps ChangeCount -> Poll reads & emits once.
	_ = prov.Write("copied-on-host")
	text, changed, err = cs.Poll()
	if err != nil || !changed || text != "copied-on-host" {
		t.Fatalf("Poll after host copy = (%q, %v, %v), want copied-on-host/true", text, changed, err)
	}

	// Second Poll with unchanged ChangeCount must NOT re-read or re-emit.
	readsAfterHost := prov.readCalls.Load()
	text2, changed2, err := cs.Poll()
	if err != nil || changed2 || text2 != "" {
		t.Fatalf("second Poll = (%q, %v, %v), want unchanged", text2, changed2, err)
	}
	if prov.readCalls.Load() != readsAfterHost {
		t.Fatalf("second Poll unexpectedly called Read()")
	}

	// Client-originated Write updates ChangeCount & lastText -> Poll must NOT echo back!
	wroteChanged, err := cs.Write("from-client")
	if err != nil || !wroteChanged {
		t.Fatalf("cs.Write(from-client) = (%v, %v), want true/nil", wroteChanged, err)
	}
	if got, _ := cs.Read(); got != "from-client" {
		t.Fatalf("cs.Read() = %q, want from-client", got)
	}
	readsAfterWrite := prov.readCalls.Load()
	if _, ch, err := cs.Poll(); err != nil || ch {
		t.Fatalf("Poll echoed client-written text back: changed=%v err=%v", ch, err)
	}
	if prov.readCalls.Load() != readsAfterWrite {
		t.Fatalf("Poll called Read() after client Write")
	}

	// Truncation cap at 1 MiB.
	huge := strings.Repeat("a", maxClipboardBytes+128)
	if _, err := cs.Write(huge); err != nil {
		t.Fatalf("cs.Write(huge): %v", err)
	}
	gotHuge, _ := cs.Read()
	if len(gotHuge) != maxClipboardBytes {
		t.Fatalf("truncated clipboard len = %d, want %d", len(gotHuge), maxClipboardBytes)
	}
}

func TestNSPasteboardWriteGuardedInGoTest(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only NSPasteboard test guard verification")
	}
	// NewPlatformClipboard must always return MemoryClipboard during `go test`.
	if _, ok := NewPlatformClipboard(false).(*MemoryClipboard); !ok {
		t.Fatalf("expected NewPlatformClipboard(false) under go test to return *MemoryClipboard")
	}
	if _, ok := NewPlatformClipboard(true).(*MemoryClipboard); !ok {
		t.Fatalf("expected NewPlatformClipboard(true) to return *MemoryClipboard")
	}
	// Even direct NSPasteboardClipboard.Write must refuse under `go test`.
	pb := newNativePasteboardForTest()
	if pb == nil {
		t.Fatalf("expected non-nil NSPasteboardClipboard on darwin")
	}
	if err := pb.Write("must-never-touch-user-clipboard"); !errors.Is(err, ErrClipboardWriteBlockedInTest) {
		t.Fatalf("NSPasteboardClipboard.Write under go test = %v, want ErrClipboardWriteBlockedInTest", err)
	}
}

func TestHTTPClipboardAuthAndCRUD(t *testing.T) {
	memClip := NewMemoryClipboard()
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:             640,
		Height:            360,
		FPS:               30,
		Codec:             CodecTypeH264,
		CursorProvider:    NewDemoCursorProvider(),
		ClipboardProvider: memClip,
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	const secret = "clip-test-secret-token-32chars!!"
	auth := NewTokenAuth(secret, "flag")
	srv := httptest.NewServer(NewHTTPMux(b, &NoopInputInjector{}, WithAuth(auth)))
	defer srv.Close()

	// Unauthenticated GET & POST /clipboard MUST return 401.
	rGetUnauth, err := http.Get(srv.URL + "/clipboard")
	if err != nil {
		t.Fatalf("unauth GET /clipboard: %v", err)
	}
	rGetUnauth.Body.Close()
	if rGetUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /clipboard = %d, want 401", rGetUnauth.StatusCode)
	}

	rPostUnauth, err := http.Post(srv.URL+"/clipboard", "application/json", strings.NewReader(`{"text":"blocked"}`))
	if err != nil {
		t.Fatalf("unauth POST /clipboard: %v", err)
	}
	rPostUnauth.Body.Close()
	if rPostUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth POST /clipboard = %d, want 401", rPostUnauth.StatusCode)
	}

	// Authenticated POST /clipboard with {"text":"..."} -> 200 OK.
	postReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/clipboard", strings.NewReader(`{"text":"hello-pulse-clip"}`))
	postReq.Header.Set("Authorization", "Bearer "+secret)
	postReq.Header.Set("Content-Type", "application/json")
	postRes, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatalf("POST /clipboard: %v", err)
	}
	var postBody map[string]any
	_ = json.NewDecoder(postRes.Body).Decode(&postBody)
	postRes.Body.Close()
	if postRes.StatusCode != http.StatusOK || postBody["ok"] != true {
		t.Fatalf("POST /clipboard = %d %+v, want 200 ok=true", postRes.StatusCode, postBody)
	}

	// Authenticated GET /clipboard -> 200 OK {"text":"hello-pulse-clip"}.
	getReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/clipboard", nil)
	getReq.Header.Set("Authorization", "Bearer "+secret)
	getRes, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET /clipboard: %v", err)
	}
	var clipResp struct {
		Text string `json:"text"`
	}
	_ = json.NewDecoder(getRes.Body).Decode(&clipResp)
	getRes.Body.Close()
	if getRes.StatusCode != http.StatusOK || clipResp.Text != "hello-pulse-clip" {
		t.Fatalf("GET /clipboard = %d %+v, want hello-pulse-clip", getRes.StatusCode, clipResp)
	}

	// Linux v8 parity: {"clip":"..."} alias.
	altReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/clipboard", strings.NewReader(`{"clip":"alt-alias-clip"}`))
	altReq.Header.Set("Authorization", "Bearer "+secret)
	altRes, err := http.DefaultClient.Do(altReq)
	if err != nil {
		t.Fatalf("POST /clipboard (clip alias): %v", err)
	}
	altRes.Body.Close()
	if altRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /clipboard (clip alias) = %d, want 200", altRes.StatusCode)
	}
	if got, _ := memClip.Read(); got != "alt-alias-clip" {
		t.Fatalf("memClip.Read() = %q, want alt-alias-clip", got)
	}

	// Unsupported HTTP method -> 405 Method Not Allowed.
	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/clipboard", nil)
	delReq.Header.Set("Authorization", "Bearer "+secret)
	delRes, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /clipboard: %v", err)
	}
	delRes.Body.Close()
	if delRes.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /clipboard = %d, want 405", delRes.StatusCode)
	}
}

func readWSClipMsg(t *testing.T, conn *websocket.Conn, timeout time.Duration) ClipboardMessage {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read waiting for clip msg failed: %v", err)
		}
		if mt != websocket.TextMessage {
			continue
		}
		var msg ClipboardMessage
		if json.Unmarshal(data, &msg) == nil && msg.Type == "clip" {
			return msg
		}
	}
	t.Fatalf("timed out waiting for {t:\"clip\"} over /ws")
	return ClipboardMessage{}
}

func TestBroadcaster_BidirectionalClipboard_WS_And_WebTransport(t *testing.T) {
	prov := newCountingClipboardProvider()
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:                 640,
		Height:                360,
		FPS:                   30,
		Codec:                 CodecTypeH264,
		CursorProvider:        NewDemoCursorProvider(),
		ClipboardProvider:     prov,
		ClipboardPollInterval: 15 * time.Millisecond,
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	// 0 viewers => 0 ChangeCount polls (only the initial Seed() call).
	seedCnt := prov.cntCalls.Load()
	time.Sleep(55 * time.Millisecond)
	if prov.cntCalls.Load() != seedCnt {
		t.Fatalf("clipboard poller ticked while 0 viewers connected: before=%d after=%d", seedCnt, prov.cntCalls.Load())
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

	// Connect WS viewer.
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer wsConn.Close()

	// Connect HTTP/3 WebTransport viewer + read bidi control stream.
	dialer, _, wtConn, err := dialGPUWebTransport(t, wtSrv.URL("127.0.0.1"), wtSrv.CertHashSHA256Base64(), nil)
	if err != nil {
		t.Fatalf("WebTransport dial failed: %v", err)
	}
	defer dialer.Close()
	defer wtConn.CloseWithError(0, "test done")

	wtCtx, wtCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer wtCancel()
	ctrlStream, err := wtConn.AcceptStream(wtCtx)
	if err != nil {
		t.Fatalf("AcceptStream(ctrl) failed: %v", err)
	}
	wtClips := make(chan ClipboardMessage, 8)
	go func() {
		r := bufio.NewReader(ctrlStream)
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				var msg ClipboardMessage
				if json.Unmarshal(bytes.TrimSpace(line), &msg) == nil && msg.Type == "clip" {
					wtClips <- msg
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// 1. Host clipboard write -> poller detects ChangeCount() bump and pushes {t:"clip"} to BOTH WS and WT!
	if err := prov.Write("host-mac-copied"); err != nil {
		t.Fatalf("prov.Write: %v", err)
	}
	wsClip := readWSClipMsg(t, wsConn, 2*time.Second)
	if wsClip.Text != "host-mac-copied" {
		t.Fatalf("ws received clip %q, want host-mac-copied", wsClip.Text)
	}
	select {
	case wtClip := <-wtClips:
		if wtClip.Text != "host-mac-copied" {
			t.Fatalf("wt received clip %q, want host-mac-copied", wtClip.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("wt did not receive host clipboard push")
	}

	// 2. Client -> Host over /ws: {t:"clip", text:"from-ws-viewer"} updates MemoryClipboard & reaches WT (no self-echo!).
	if err := wsConn.WriteJSON(map[string]any{"t": "clip", "text": "from-ws-viewer"}); err != nil {
		t.Fatalf("ws write clip: %v", err)
	}
	select {
	case wtClip := <-wtClips:
		if wtClip.Text != "from-ws-viewer" {
			t.Fatalf("wt received clip %q, want from-ws-viewer", wtClip.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("wt did not receive clip relayed from ws viewer")
	}
	if got, _ := prov.Read(); got != "from-ws-viewer" {
		t.Fatalf("host clipboard = %q, want from-ws-viewer", got)
	}

	// 3. Client -> Host over /wt bidi control stream: {t:"clip", text:"from-wt-viewer"} updates MemoryClipboard & reaches WS!
	if _, err := ctrlStream.Write([]byte(`{"t":"clip","text":"from-wt-viewer"}` + "\n")); err != nil {
		t.Fatalf("wt write clip: %v", err)
	}
	wsClip2 := readWSClipMsg(t, wsConn, 2*time.Second)
	if wsClip2.Text != "from-wt-viewer" {
		t.Fatalf("ws received clip %q, want from-wt-viewer", wsClip2.Text)
	}
	if got, _ := prov.Read(); got != "from-wt-viewer" {
		t.Fatalf("host clipboard = %q, want from-wt-viewer", got)
	}

	// 4. REST POST /clipboard updates host clipboard AND pushes {t:"clip"} to connected viewers!
	postRes, err := http.Post(httpSrv.URL+"/clipboard", "application/json", strings.NewReader(`{"text":"from-http-post"}`))
	if err != nil {
		t.Fatalf("POST /clipboard: %v", err)
	}
	postRes.Body.Close()
	if postRes.StatusCode != http.StatusOK {
		t.Fatalf("POST /clipboard status = %d, want 200", postRes.StatusCode)
	}
	wsClip3 := readWSClipMsg(t, wsConn, 2*time.Second)
	if wsClip3.Text != "from-http-post" {
		t.Fatalf("ws received clip %q, want from-http-post", wsClip3.Text)
	}
	select {
	case wtClip3 := <-wtClips:
		if wtClip3.Text != "from-http-post" {
			t.Fatalf("wt received clip %q, want from-http-post", wtClip3.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("wt did not receive clip from POST /clipboard")
	}
}
