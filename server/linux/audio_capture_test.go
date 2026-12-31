package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pulse-v8-daemon/webui"

	"github.com/gorilla/websocket"
)

func TestAudioCaptureOptionsAndArgBuilders(t *testing.T) {
	pwArgs := buildPwCatArgs("", 48000, 2, 20)
	pwJoined := strings.Join(pwArgs, " ")
	for _, want := range []string{"--record", "--raw", "--format=s16", "--rate=48000", "--channels=2", "--latency=20ms", "stream.capture.sink=true"} {
		if !strings.Contains(pwJoined, want) {
			t.Fatalf("buildPwCatArgs missing %q: %v", want, pwArgs)
		}
	}
	if pwArgs[len(pwArgs)-1] != "-" {
		t.Fatalf("buildPwCatArgs should output to stdout '-', got %v", pwArgs)
	}

	pwDevArgs := buildPwCatArgs("alsa_output.pci.monitor", 48000, 2, 20)
	if !strings.Contains(strings.Join(pwDevArgs, " "), "--target=alsa_output.pci.monitor") {
		t.Fatalf("buildPwCatArgs missing --target: %v", pwDevArgs)
	}

	paArgs := buildParecArgs("sink.monitor", 48000, 2, 20)
	paJoined := strings.Join(paArgs, " ")
	for _, want := range []string{"--format=s16le", "--rate=48000", "--channels=2", "--latency-msec=20", "--device=sink.monitor"} {
		if !strings.Contains(paJoined, want) {
			t.Fatalf("buildParecArgs missing %q: %v", want, paArgs)
		}
	}

	norm := normalizeAudioCaptureOptions(AudioCaptureOptions{})
	if norm.SampleRate != 48000 || norm.Channels != 2 || norm.FrameMs != 20 || norm.DemoFreqHz != 440.0 {
		t.Fatalf("unexpected defaults: %+v", norm)
	}
}

func TestAudioDisabledAndCLIFlags(t *testing.T) {
	abOff := NewLiveAudioBroadcaster(AudioCaptureOptions{Enabled: false, DemoAudio: false}, nil)
	defer abOff.Close()
	if abOff.Start() {
		t.Fatal("expected disabled audio broadcaster Start() == false")
	}
	st := abOff.Stats()
	if st.Available || st.Running {
		t.Fatalf("expected disabled audio stats unavailable/not running, got %+v", st)
	}

	var out, errBuf bytes.Buffer
	if rc := dispatchCLI([]string{"serve", "--help"}, &out, &errBuf); rc != 0 {
		t.Fatalf("serve --help exit=%d", rc)
	}
	help := errBuf.String()
	for _, flagName := range []string{"-audio", "-demo-audio"} {
		if !strings.Contains(help, flagName) {
			t.Fatalf("serve --help missing %q:\n%s", flagName, help)
		}
	}
}

func TestDemoAudioEndToEnd0x04OverWebSocket(t *testing.T) {
	b := NewV8Broadcaster(":999", DefaultPreset, 1280, 720, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()

	ab := NewLiveAudioBroadcaster(AudioCaptureOptions{
		Enabled:    true,
		DemoAudio:  true,
		SampleRate: 48000,
		Channels:   2,
		FrameMs:    20,
		DemoFreqHz: 440.0,
	}, b.MonotonicPtsUs)
	defer ab.Close()
	b.SetAudioBroadcaster(ab)
	if !ab.Start() {
		t.Fatal("expected --demo-audio broadcaster Start() == true")
	}

	mux := newHTTPMux(b, nil, nil, nil, ":999", "/bin/true")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}

	var gotAudio []AudioFrameHeader
	var peakMax int32
	var rmsMax float64
	deadline := time.Now().Add(2 * time.Second)
	for len(gotAudio) < 4 && time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		mt, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws while waiting for 0x04 audio: %v", err)
		}
		if mt != websocket.BinaryMessage || len(data) == 0 || data[0] != AudioWireMagic {
			continue
		}
		hdr, payload, err := DecodeAudioHeader(data)
		if err != nil {
			t.Fatalf("DecodeAudioHeader: %v", err)
		}
		if hdr.Codec != AudioCodecPCM16 || hdr.SampleRate != 48000 || hdr.Channels != 2 || hdr.FrameMs != 20 {
			t.Fatalf("unexpected 0x04 audio header: %+v", hdr)
		}
		if len(payload) != AudioDefaultPCM16FrameBytes {
			t.Fatalf("unexpected PCM16 payload len = %d, want %d", len(payload), AudioDefaultPCM16FrameBytes)
		}
		peak, rms := AnalyzePCM16Energy(payload)
		if peak > peakMax {
			peakMax = peak
		}
		if rms > rmsMax {
			rmsMax = rms
		}
		if len(gotAudio) > 0 && hdr.Seq <= gotAudio[len(gotAudio)-1].Seq {
			t.Fatalf("audio seq not monotonic: prev=%d cur=%d", gotAudio[len(gotAudio)-1].Seq, hdr.Seq)
		}
		gotAudio = append(gotAudio, hdr)
	}

	if len(gotAudio) < 4 {
		t.Fatalf("expected >= 4 0x04 audio frames over /ws, got %d", len(gotAudio))
	}
	if peakMax < 7500 || rmsMax < 5000 {
		t.Fatalf("expected 440Hz demo sine amplitude ~8192 (RMS ~5792), got peak=%d rms=%.1f", peakMax, rmsMax)
	}

	st := ab.Stats()
	if !st.Available || !st.Running || st.FramesSent < 4 || st.Subscribers != 1 {
		t.Fatalf("unexpected audio stats while connected: %+v", st)
	}

	_ = conn.Close()
	waitUnsub := time.Now().Add(1 * time.Second)
	for ab.SubscriberCount() > 0 && time.Now().Before(waitUnsub) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := ab.SubscriberCount(); got != 0 {
		t.Fatalf("expected 0 audio subscribers after ws disconnect, got %d", got)
	}
}

func TestWebSocketPingPongAndScrollAckGating(t *testing.T) {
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

	// Consume hello.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read hello: %v", err)
	}

	// 1. Ping -> immediate pong with exact ts & scrollAck=true, without waking idle capture.
	b.inputWoke.Store(false)
	wantTs := 12345.67
	if err := conn.WriteJSON(map[string]any{"t": "ping", "ts": wantTs}); err != nil {
		t.Fatalf("write ping: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, rawPong, err := conn.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("read pong failed: mt=%d err=%v", mt, err)
	}
	var pong wsPongMessage
	if err := json.Unmarshal(rawPong, &pong); err != nil {
		t.Fatalf("unmarshal pong: %v (%q)", err, string(rawPong))
	}
	if pong.Type != "pong" || math.Abs(pong.Ts-wantTs) > 1e-6 || !pong.ScrollAck {
		t.Fatalf("unexpected pong: %+v (raw=%s)", pong, string(rawPong))
	}
	if b.inputWoke.Load() {
		t.Fatal("ping heartbeat must not wake idle capture loop")
	}

	// 2. Scroll before initial keyframe: a dropped delta frame must NOT pop pendingScroll or emit orphan scrollAck!
	if err := conn.WriteJSON(map[string]any{"t": "wp", "x": 0.5, "y": 0.5, "dx": 0, "dy": 80, "scrollSeq": 11}); err != nil {
		t.Fatalf("write wp: %v", err)
	}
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

	deltaPkt := EncodeV8Frame(V8FrameHeader{
		Flags:   FlagV8Is444,
		Width:   1280,
		Height:  720,
		Epoch:   1,
		FrameID: 1,
	}, []byte{0, 0, 0, 1, 0x41, 0x01})
	b.broadcastFrame(deltaPkt, 1, 1, false, time.Now())
	if got := b.ScrollAckSeq(); got != 0 {
		t.Fatalf("dropped delta frame should not advance scrollAckSeq, got %d", got)
	}

	// Now send keyframe -> scrollAck(11) MUST arrive cleanly right before the 0x06 keyframe!
	keyPkt := EncodeV8Frame(V8FrameHeader{
		Flags:   FlagV8IsKey | FlagV8Is444,
		Width:   1280,
		Height:  720,
		Epoch:   1,
		FrameID: 2,
	}, []byte{0, 0, 0, 1, 0x65, 0x88})
	b.broadcastFrame(keyPkt, 1, 2, true, time.Now())

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mtAck, rawAck, err := conn.ReadMessage()
	if err != nil || mtAck != websocket.TextMessage {
		t.Fatalf("expected scrollAck text frame, got mt=%d err=%v", mtAck, err)
	}
	var ack ScrollAckMessage
	if err := json.Unmarshal(rawAck, &ack); err != nil {
		t.Fatalf("unmarshal scrollAck: %v", err)
	}
	if ack.Type != "scrollAck" || ack.ScrollSeq != 11 || ack.ActualDy != 80 {
		t.Fatalf("unexpected scrollAck: %+v", ack)
	}
	mtVid, rawVid, err := conn.ReadMessage()
	if err != nil || mtVid != websocket.BinaryMessage || rawVid[0] != WireMagicV8 {
		t.Fatalf("expected 0x06 video frame after scrollAck, got mt=%d err=%v", mtVid, err)
	}
	if got := b.ScrollAckSeq(); got != 11 {
		t.Fatalf("broadcaster ScrollAckSeq() = %d, want 11", got)
	}
}

func TestWebUIServesAudioWorkletJS(t *testing.T) {
	h := webui.Handler()
	req := httptest.NewRequest(http.MethodGet, "/pulse-audio-worklet.js", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /pulse-audio-worklet.js status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/javascript; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want application/javascript; charset=utf-8", ct)
	}
	body := rec.Body.String()
	for _, want := range []string{"PulseAudioProcessor", `registerProcessor("pulse-audio-processor"`, "audioBufferMs", "audioUnderruns", "audioFramesPlayed"} {
		if !strings.Contains(body, want) {
			t.Fatalf("/pulse-audio-worklet.js missing %q", want)
		}
	}
}

// TestLiveGoServerHarness acts as a real Go V8Broadcaster + ws.go + DesktopAudioBroadcaster(--demo-audio)
// integration bridge when PULSE_LIVE_HARNESS=1 is set by Playwright (test-perception-timewarp.mjs).
// During normal `go test ./...`, it runs a fast in-process sanity check and exits immediately.
func TestLiveGoServerHarness(t *testing.T) {
	b := NewV8Broadcaster(":999", DefaultPreset, 640, 360, 60, DefaultBaseCRF, DefaultMaxKbps)
	defer b.Close()

	ab := NewLiveAudioBroadcaster(AudioCaptureOptions{
		Enabled:    true,
		DemoAudio:  true,
		SampleRate: 48000,
		Channels:   2,
		FrameMs:    20,
		DemoFreqHz: 440.0,
	}, b.MonotonicPtsUs)
	defer ab.Close()
	b.SetAudioBroadcaster(ab)
	if !ab.Start() {
		t.Fatal("failed to start demo audio broadcaster")
	}

	if os.Getenv("PULSE_LIVE_HARNESS") != "1" {
		deadline := time.Now().Add(500 * time.Millisecond)
		for ab.Stats().FramesSent < 2 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if ab.Stats().FramesSent < 2 {
			t.Fatalf("expected demo audio frames >= 2, got %+v", ab.Stats())
		}
		return
	}

	baseMux := newHTTPMux(b, nil, nil, nil, ":999", "/bin/true")
	var frameSeq atomic.Uint32
	doneCh := make(chan struct{})

	topMux := http.NewServeMux()
	topMux.Handle("/", baseMux)
	topMux.HandleFunc("/__harness/push-frame", func(w http.ResponseWriter, r *http.Request) {
		annexB, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil || len(annexB) == 0 {
			http.Error(w, "empty frame", http.StatusBadRequest)
			return
		}
		wPx, _ := strconv.Atoi(r.URL.Query().Get("w"))
		hPx, _ := strconv.Atoi(r.URL.Query().Get("h"))
		if wPx <= 0 {
			wPx = 640
		}
		if hPx <= 0 {
			hPx = 360
		}
		isKey := r.URL.Query().Get("key") != "0"
		fid := frameSeq.Add(1)
		flags := FlagV8Is444
		if isKey {
			flags |= FlagV8IsKey
		}
		pkt := EncodeV8Frame(V8FrameHeader{
			Magic:       WireMagicV8,
			Flags:       flags,
			Width:       uint16(wPx),
			Height:      uint16(hPx),
			Epoch:       1,
			FrameID:     fid,
			ServerPtsUs: b.MonotonicPtsUs(),
			GrabConvUs:  400,
			EncUs:       900,
			CRFQ4:       EncodeCRFQ4(18.0),
		}, annexB)
		if rectRaw := strings.TrimSpace(r.URL.Query().Get("rect")); rectRaw != "" {
			parts := strings.Split(rectRaw, ",")
			if len(parts) == 4 {
				rx, _ := strconv.Atoi(parts[0])
				ry, _ := strconv.Atoi(parts[1])
				rw, _ := strconv.Atoi(parts[2])
				rh, _ := strconv.Atoi(parts[3])
				b.SetLastChangedRect(rx, ry, rw, rh, true)
			}
		}
		b.broadcastFrame(pkt, 1, fid, isKey, time.Now())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":           true,
			"fid":          fid,
			"scrollAckSeq": b.ScrollAckSeq(),
			"viewers":      b.viewerCount(),
		})
	})
	topMux.HandleFunc("/__harness/push-cursor", func(w http.ResponseWriter, r *http.Request) {
		pkt, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
		if err != nil || len(pkt) < CursorWireHeaderLen {
			http.Error(w, "invalid cursor", http.StatusBadRequest)
			return
		}
		b.BroadcastCursor(pkt)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "cursorHash": b.CursorHash()})
	})
	topMux.HandleFunc("/__harness/pending-scroll", func(w http.ResponseWriter, _ *http.Request) {
		b.scrollMu.Lock()
		count := len(b.pendingScroll)
		var maxSeq uint64
		var sumDx, sumDy float64
		for _, p := range b.pendingScroll {
			if p.seq > maxSeq {
				maxSeq = p.seq
			}
			sumDx += p.dx
			sumDy += p.dy
		}
		b.scrollMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"pending": count,
			"maxSeq":  maxSeq,
			"dx":      sumDx,
			"dy":      sumDy,
			"ackSeq":  b.ScrollAckSeq(),
			"audio":   ab.Stats(),
		})
	})
	topMux.HandleFunc("/__harness/quit", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		select {
		case <-doneCh:
		default:
			close(doneCh)
		}
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: topMux}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	fmt.Printf("HARNESS_READY http://%s\n", ln.Addr().String())
	select {
	case <-doneCh:
	case <-time.After(60 * time.Second):
	}
}
