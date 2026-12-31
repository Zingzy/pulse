package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCLISubcommandsVersionDoctorAndHelp(t *testing.T) {
	// 1. `pulse version`
	var out, errBuf bytes.Buffer
	if rc := dispatchCLI([]string{"version"}, &out, &errBuf); rc != 0 {
		t.Fatalf("version exit=%d stderr=%q", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "pulse v"+pulseVersion) || !strings.Contains(out.String(), CodecHigh444) {
		t.Fatalf("unexpected version output: %q", out.String())
	}

	// 2. `pulse doctor` (safe headless checks; never touches host display/focus on macOS)
	out.Reset()
	errBuf.Reset()
	if rc := dispatchCLI([]string{"doctor"}, &out, &errBuf); rc != 0 {
		t.Fatalf("doctor exit=%d stdout=%q stderr=%q", rc, out.String(), errBuf.String())
	}
	docOut := out.String()
	for _, want := range []string{"CHECK", "STATUS", "DETAIL", "platform", "x11-display", "libx264", "fec-wasm", "udp-quic"} {
		if !strings.Contains(docOut, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, docOut)
		}
	}

	// 3. `pulse doctor --json`
	out.Reset()
	errBuf.Reset()
	if rc := dispatchCLI([]string{"doctor", "--json"}, &out, &errBuf); rc != 0 {
		t.Fatalf("doctor --json exit=%d stderr=%q", rc, errBuf.String())
	}
	var checks []DoctorCheck
	if err := json.Unmarshal(out.Bytes(), &checks); err != nil {
		t.Fatalf("invalid doctor json: %v\n%s", err, out.String())
	}
	if len(checks) < 5 {
		t.Fatalf("expected >= 5 doctor checks, got %d", len(checks))
	}

	// 4. `pulse serve --help` and bare `pulse --help` (backwards-compat default to serve)
	out.Reset()
	errBuf.Reset()
	if rc := dispatchCLI([]string{"serve", "--help"}, &out, &errBuf); rc != 0 {
		t.Fatalf("serve --help exit=%d", rc)
	}
	serveHelp := errBuf.String()
	for _, flagName := range []string{"-intra-refresh", "-adaptive-fec", "-hide-remote-cursor", "-token", "-no-auth"} {
		if !strings.Contains(serveHelp, flagName) {
			t.Fatalf("serve --help missing flag %q:\n%s", flagName, serveHelp)
		}
	}

	// Bare flag syntax defaults to serve (`pulse -h` vs `pulse --listen ...` parsed by serve).
	out.Reset()
	errBuf.Reset()
	if rc := dispatchCLI([]string{"-help"}, &out, &errBuf); rc != 0 {
		t.Fatalf("-help exit=%d", rc)
	}
	if !strings.Contains(errBuf.String(), "-adaptive-fec") {
		t.Fatalf("bare -help should route to serve FlagSet, got stderr=%q stdout=%q", errBuf.String(), out.String())
	}

	// Unknown subcommand returns non-zero cleanly.
	out.Reset()
	errBuf.Reset()
	if rc := dispatchCLI([]string{"bogus-cmd"}, &out, &errBuf); rc != 2 {
		t.Fatalf("unknown subcommand exit=%d, want 2", rc)
	}
}

func TestLiveIntegration_Cursor09ScrollAckAndRecoveryOverWebSocket(t *testing.T) {
	b := NewV8Broadcaster(":999", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()
	b.SetIntraRefresh(true)

	// Pre-populate a 0x09 cursor shape so newly joining clients receive it immediately.
	cursor1RGBA := makeCursorRGBA(16, 16, 11)
	cursor1Pkt, err := EncodeCursorFrame(CursorFrame{HotX: 2, HotY: 3, W: 16, H: 16, RGBA: cursor1RGBA})
	if err != nil {
		t.Fatalf("EncodeCursorFrame 1: %v", err)
	}
	wantHash1 := HashCursorRGBA(cursor1RGBA)
	b.BroadcastCursor(cursor1Pkt)

	mux := newHTTPMux(b, nil, nil, nil, ":99", "/bin/true")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	// 1. Receive hello (text) followed immediately by cached 0x09 cursor (binary).
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt1, msg1, err := conn.ReadMessage()
	if err != nil || mt1 != websocket.TextMessage || !bytes.Contains(msg1, []byte(`"t":"hello"`)) {
		t.Fatalf("expected hello text frame, got mt=%d msg=%q err=%v", mt1, string(msg1), err)
	}

	mt2, msg2, err := conn.ReadMessage()
	if err != nil || mt2 != websocket.BinaryMessage {
		t.Fatalf("expected cached 0x09 binary cursor frame on join, got mt=%d err=%v", mt2, err)
	}
	decCur, err := DecodeCursorFrame(msg2)
	if err != nil || decCur.Hash != wantHash1 || decCur.HotX != 2 || decCur.HotY != 3 || decCur.W != 16 || decCur.H != 16 {
		t.Fatalf("cached cursor decode mismatch: %+v err=%v", decCur, err)
	}

	// 2. Broadcast a second live 0x09 cursor shape update and verify delivery.
	cursor2RGBA := makeCursorRGBA(24, 24, 22)
	cursor2Pkt, err := EncodeCursorFrame(CursorFrame{HotX: 10, HotY: 12, W: 24, H: 24, RGBA: cursor2RGBA})
	if err != nil {
		t.Fatalf("EncodeCursorFrame 2: %v", err)
	}
	wantHash2 := HashCursorRGBA(cursor2RGBA)
	b.BroadcastCursor(cursor2Pkt)

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt3, msg3, err := conn.ReadMessage()
	if err != nil || mt3 != websocket.BinaryMessage {
		t.Fatalf("expected live 0x09 cursor update, got mt=%d err=%v", mt3, err)
	}
	decCur2, err := DecodeCursorFrame(msg3)
	if err != nil || decCur2.Hash != wantHash2 || decCur2.W != 24 || decCur2.H != 24 {
		t.Fatalf("live cursor2 mismatch: %+v err=%v", decCur2, err)
	}

	// 3. Send wp wheel event with scrollSeq, dispatch next encoded frame, expect scrollAck BEFORE frame!
	if err := conn.WriteJSON(map[string]any{
		"t":         "wp",
		"x":         0.5,
		"y":         0.5,
		"dx":        -12,
		"dy":        120,
		"scrollSeq": 42,
	}); err != nil {
		t.Fatalf("write wp: %v", err)
	}
	// Give ws reader loop a moment to process wp before dispatching frame.
	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		b.scrollMu.Lock()
		n := len(b.pendingScroll)
		b.scrollMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	rng := rand.New(rand.NewSource(77))
	keyPkt := makeRandomV8WireFrame(rng, 1, 1, true, 1200)
	b.broadcastFrame(keyPkt, 1, 1, true, time.Now())

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mtAck, rawAck, err := conn.ReadMessage()
	if err != nil || mtAck != websocket.TextMessage {
		t.Fatalf("expected scrollAck text message, got mt=%d err=%v", mtAck, err)
	}
	var ack ScrollAckMessage
	if err := json.Unmarshal(rawAck, &ack); err != nil {
		t.Fatalf("unmarshal scrollAck: %v (%q)", err, string(rawAck))
	}
	if ack.Type != "scrollAck" || ack.ScrollSeq != 42 || ack.Seq != 42 || ack.ActualDx != -12 || ack.ActualDy != 120 {
		t.Fatalf("unexpected scrollAck payload: %+v (raw=%s)", ack, string(rawAck))
	}

	mtVid, rawVid, err := conn.ReadMessage()
	if err != nil || mtVid != websocket.BinaryMessage || rawVid[0] != WireMagicV8 {
		t.Fatalf("expected 0x06 video frame after scrollAck, got mt=%d err=%v", mtVid, err)
	}

	// 4. Send {t:"nack"} and {t:"kf", force:false, acked_fid:1} under intra-refresh -> triggers LTR/intra-refresh recoveryCount!
	if err := conn.WriteJSON(map[string]any{"t": "ack", "ep": 1, "fid": 1}); err != nil {
		t.Fatalf("write ack: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{"t": "nack", "fid": 1}); err != nil {
		t.Fatalf("write nack: %v", err)
	}
	if err := conn.WriteJSON(map[string]any{"t": "kf", "force": false, "acked_fid": 1}); err != nil {
		t.Fatalf("write kf recovery: %v", err)
	}

	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && b.RecoveryCount() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := b.RecoveryCount(); got < 2 {
		t.Fatalf("expected recoveryCount >= 2 after nack+kf with intraRefresh=true, got %d", got)
	}

	// 5. Verify /api/stats exposes all live Track A & Track B fields!
	resp, err := http.Get(srv.URL + "/api/stats")
	if err != nil {
		t.Fatalf("GET /api/stats: %v", err)
	}
	var st map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		resp.Body.Close()
		t.Fatalf("decode /api/stats: %v", err)
	}
	resp.Body.Close()

	for _, key := range []string{"fecRegime", "fecOverheadPct", "fecParityShards", "intraRefresh", "recoveryCount", "cursorHash", "scrollAckSeq"} {
		if _, ok := st[key]; !ok {
			t.Fatalf("/api/stats missing required field %q: %+v", key, st)
		}
	}
	if st["intraRefresh"] != true {
		t.Fatalf("intraRefresh = %v, want true", st["intraRefresh"])
	}
	if uint32(st["cursorHash"].(float64)) != wantHash2 {
		t.Fatalf("cursorHash = %v, want %d", st["cursorHash"], wantHash2)
	}
	if uint64(st["scrollAckSeq"].(float64)) != 42 {
		t.Fatalf("scrollAckSeq = %v, want 42", st["scrollAckSeq"])
	}
	if uint64(st["recoveryCount"].(float64)) < 2 {
		t.Fatalf("recoveryCount = %v, want >= 2", st["recoveryCount"])
	}
}

func TestLiveIntegration_WebTransportAdaptiveFEC0x09CursorAndScrollAck(t *testing.T) {
	b := NewV8Broadcaster(":999", DefaultPreset, 1920, 1080, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()
	b.SetIntraRefresh(true)

	// Seed cached 0x09 cursor before WebTransport client joins.
	curRGBA := makeCursorRGBA(20, 20, 7)
	curPkt, err := EncodeCursorFrame(CursorFrame{HotX: 4, HotY: 5, W: 20, H: 20, RGBA: curRGBA})
	if err != nil {
		t.Fatalf("EncodeCursorFrame: %v", err)
	}
	wantCurHash := HashCursorRGBA(curRGBA)
	b.BroadcastCursor(curPkt)

	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr:  "127.0.0.1:0",
		AdaptiveFEC: BoolPtr(true),
		Host:        b,
		PacerConfig: PacerConfig{FPS: 60, TargetSpread: 2 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("srv.Start: %v", err)
	}
	defer func() { _ = srv.Close() }()
	b.SetFECStatsProvider(srv.FECSummary)

	dialer, clientSess := dialV8WebTransportWithPinnedHash(t, srv.URL("127.0.0.1"), srv.CertHashSHA256Base64())
	defer dialer.Close()

	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctrlCancel()
	ctrlStream, err := clientSess.AcceptStream(ctrlCtx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "accept failed")
		t.Fatalf("AcceptStream: %v", err)
	}
	defer func() {
		_ = ctrlStream.Close()
		_ = clientSess.CloseWithError(0, "done")
		deadline := time.Now().Add(2 * time.Second)
		for srv.SessionCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ctrlReader := bufio.NewReader(ctrlStream)
	helloLine, err := ctrlReader.ReadBytes('\n')
	if err != nil || !bytes.Contains(helloLine, []byte(`"t":"hello"`)) {
		t.Fatalf("read hello failed: %q err=%v", string(helloLine), err)
	}

	// 1. Receive cached 0x09 cursor over unidirectional QUIC stream on join!
	uniCtx, uniCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer uniCancel()
	uniStr, err := clientSess.AcceptUniStream(uniCtx)
	if err != nil {
		t.Fatalf("AcceptUniStream(0x09 cursor) failed: %v", err)
	}
	gotCurBytes, err := io.ReadAll(uniStr)
	if err != nil {
		t.Fatalf("ReadAll(0x09 cursor) failed: %v", err)
	}
	decCur, err := DecodeCursorFrame(gotCurBytes)
	if err != nil || decCur.Hash != wantCurHash || decCur.W != 20 || decCur.H != 20 {
		t.Fatalf("WT 0x09 cursor mismatch: %+v err=%v", decCur, err)
	}

	// 2. Clean link Adaptive FEC: IDR has M=1 parity shard, P-frame has M=0 (0% parity)!
	rng := rand.New(rand.NewSource(999))
	idrFrame := makeRandomV8WireFrame(rng, 1, 1, true, 4000)
	pFrameClean := makeRandomV8WireFrame(rng, 1, 2, false, 4000)

	b.broadcastFrame(idrFrame, 1, 1, true, time.Now())
	b.broadcastFrame(pFrameClean, 1, 2, false, time.Now())

	reasm := NewStripeReassembler()
	recvCtx, recvCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer recvCancel()

	var idrM, pCleanM uint8
	seenCleanFrames := 0
	for seenCleanFrames < 2 {
		dgram, err := clientSess.ReceiveDatagram(recvCtx)
		if err != nil {
			t.Fatalf("ReceiveDatagram(clean): %v", err)
		}
		hdr, _, err := DecodeStripeHeader(dgram)
		if err != nil {
			t.Fatalf("DecodeStripeHeader: %v", err)
		}
		if hdr.FrameID == 1 {
			idrM = hdr.M
		} else if hdr.FrameID == 2 {
			pCleanM = hdr.M
		}
		if _, _, done, err := reasm.Ingest(dgram); err != nil {
			t.Fatalf("reasm.Ingest: %v", err)
		} else if done {
			seenCleanFrames++
		}
	}
	if idrM != 1 {
		t.Fatalf("clean IDR parity M = %d, want 1", idrM)
	}
	if pCleanM != 0 {
		t.Fatalf("clean P-frame parity M = %d, want 0 (0%% overhead on clean link!)", pCleanM)
	}

	// 3. Send wp with scrollSeq + NACK over QUIC bidi control stream -> escalates Adaptive FEC to bursty + emits scrollAck!
	if _, err := ctrlStream.Write([]byte(`{"t":"wp","x":0.4,"y":0.6,"dx":0,"dy":95,"scrollSeq":7}` + "\n")); err != nil {
		t.Fatalf("write wp over WT: %v", err)
	}
	if _, err := ctrlStream.Write([]byte(`{"t":"nack","fid":2,"acked_fid":1,"shards_sent":10,"shards_lost":3,"max_burst":3,"rtt_ms":45}` + "\n")); err != nil {
		t.Fatalf("write nack over WT: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := b.Stats()
		if st.FECRegime == "bursty" && st.RecoveryCount >= 1 {
			b.scrollMu.Lock()
			hasPending := len(b.pendingScroll) > 0
			b.scrollMu.Unlock()
			if hasPending {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Dispatch next P-frame -> must carry burst-proof parity M >= 4 AND emit scrollAck(7)!
	pFrameBursty := makeRandomV8WireFrame(rng, 1, 3, false, 8000)
	b.broadcastFrame(pFrameBursty, 1, 3, false, time.Now())

	ackLine, err := ctrlReader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read WT scrollAck: %v", err)
	}
	var scAck ScrollAckMessage
	if err := json.Unmarshal(bytes.TrimSpace(ackLine), &scAck); err != nil {
		t.Fatalf("unmarshal WT scrollAck: %v (%q)", err, string(ackLine))
	}
	if scAck.Type != "scrollAck" || scAck.ScrollSeq != 7 || scAck.ActualDy != 95 {
		t.Fatalf("unexpected WT scrollAck: %+v", scAck)
	}

	var burstM uint8
	for {
		dgram, err := clientSess.ReceiveDatagram(recvCtx)
		if err != nil {
			t.Fatalf("ReceiveDatagram(bursty): %v", err)
		}
		hdr, _, err := DecodeStripeHeader(dgram)
		if err != nil {
			t.Fatalf("DecodeStripeHeader(bursty): %v", err)
		}
		if hdr.FrameID == 3 {
			burstM = hdr.M
		}
		if _, _, done, err := reasm.Ingest(dgram); err != nil {
			t.Fatalf("reasm.Ingest(bursty): %v", err)
		} else if done && hdr.FrameID == 3 {
			break
		}
	}
	if burstM < 4 {
		t.Fatalf("bursty P-frame parity M = %d, want >= 4 after 3-shard burst NACK", burstM)
	}

	// Verify /api/stats reflects live Adaptive FEC + recovery + cursor + scrollAck!
	st := b.Stats()
	if st.FECRegime != "bursty" || st.FECParityShards < 5 || st.FECOverheadPct <= 0 {
		t.Fatalf("unexpected live FEC stats in broadcaster.Stats(): regime=%q parity=%d overhead=%.2f%%", st.FECRegime, st.FECParityShards, st.FECOverheadPct)
	}
	if st.CursorHash != wantCurHash || st.ScrollAckSeq != 7 || st.RecoveryCount < 1 || !st.IntraRefresh {
		t.Fatalf("unexpected live Track A/B stats: %+v", st)
	}

	// 4. Verify 30 clean ACKs decay Adaptive FEC smoothly back to "clean"!
	for i := uint32(10); i < 42; i++ {
		if _, err := ctrlStream.Write([]byte(`{"t":"ack","ep":1,"fid":3}` + "\n")); err != nil {
			t.Fatalf("write clean ack #%d: %v", i, err)
		}
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && b.Stats().FECRegime != "clean" {
		time.Sleep(10 * time.Millisecond)
	}
	if got := b.Stats().FECRegime; got != "clean" {
		t.Fatalf("expected FEC regime to decay back to clean after 30+ ACKs, got %q", got)
	}
}
