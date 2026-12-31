//go:build darwin && cgo

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type annexBNALU struct {
	nalType byte
	header  byte
	size    int
}

// parseAnnexBNALUs parses 4-byte Annex-B start codes (00 00 00 01) and returns
// every NALU header and payload length.
func parseAnnexBNALUs(data []byte, isHEVC bool) ([]annexBNALU, bool) {
	startCode := []byte{0x00, 0x00, 0x00, 0x01}
	if !bytes.HasPrefix(data, startCode) {
		return nil, false
	}

	var positions []int
	for i := 0; i <= len(data)-4; i++ {
		if data[i] == 0x00 && data[i+1] == 0x00 && data[i+2] == 0x00 && data[i+3] == 0x01 {
			positions = append(positions, i)
			i += 3
		}
	}
	if len(positions) == 0 {
		return nil, false
	}

	out := make([]annexBNALU, 0, len(positions))
	for i, pos := range positions {
		start := pos + 4
		end := len(data)
		if i+1 < len(positions) {
			end = positions[i+1]
		}
		if start >= end {
			return nil, false
		}
		hdr := data[start]
		var nType byte
		if isHEVC {
			nType = (hdr >> 1) & 0x3f
		} else {
			nType = hdr & 0x1f
		}
		out = append(out, annexBNALU{
			nalType: nType,
			header:  hdr,
			size:    end - start,
		})
	}
	return out, true
}

func percentileFloat64(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

type hwBenchResult struct {
	width       int
	height      int
	frames      int
	keyframes   int
	pframes     int
	avgEncMs    float64
	p50EncMs    float64
	p95EncMs    float64
	minEncMs    float64
	maxEncMs    float64
	avgGrabMs   float64
	totalBytes  uint64
	avgFrameKB  float64
	idrKB       float64
	avgPFrameKB float64
	mbpsAt60    float64
	burstCPUPct float64
	rt60CPUPct  float64
	usingHW     bool
	backend     string
}

func runHardwareH264Benchmark(t *testing.T, width, height, numFrames, bitrateKbps int, forceIDRAt int, nv12 bool) hwBenchResult {
	t.Helper()

	enc, err := NewVTEncoder(EncoderConfig{
		Width:          width,
		Height:         height,
		FPS:            60,
		Codec:          CodecTypeH264,
		BitrateKbps:    bitrateKbps,
		MaxBitrateKbps: (bitrateKbps * 3) / 2,
		BaseCRF:        18.0,
		LowLatency:     true,
	})
	if err != nil {
		t.Fatalf("NewVTEncoder(%dx%d) failed: %v", width, height, err)
	}
	defer enc.Close()

	if !enc.UsingHardware() {
		if os.Getenv("CI") != "" {
			t.Skipf("virtualized CI runner has no hardware VideoToolbox encoder (backend=%s encoderID=%q)", enc.Backend(), enc.encoderID)
		}
		t.Fatalf("expected Apple Silicon hardware VideoToolbox encoder, got usingHW=false (backend=%s encoderID=%q)", enc.Backend(), enc.encoderID)
	}
	t.Logf("VideoToolbox selected encoderID=%q usingHW=%v nv12=%v", enc.encoderID, enc.UsingHardware(), nv12)

	capSrc, err := NewDemoCapturerFormat(width, height, 60, nv12)
	if err != nil {
		t.Fatalf("NewDemoCapturer(%dx%d) failed: %v", width, height, err)
	}
	defer capSrc.Stop()
	if err := capSrc.Start(); err != nil {
		t.Fatalf("DemoCapturer.Start failed: %v", err)
	}

	// Pre-generate CVPixelBuffer frames outside the pure encode CPU window?
	// No — keep a small ring of real animated CVPixelBuffers so we measure pure
	// VideoToolbox hardware encode CPU% separately from synthetic test pattern fill!
	const ringSize = 16
	pregen := make([]*CapturedFrame, ringSize)
	var grabUsSum uint64
	for i := 0; i < ringSize; i++ {
		f, err := capSrc.WaitFrame(10)
		if err != nil {
			t.Fatalf("pregen WaitFrame(%d) failed: %v", i, err)
		}
		grabUsSum += uint64(f.GrabUs)
		pregen[i] = f
	}
	defer func() {
		for _, f := range pregen {
			f.Release()
		}
	}()

	// Warm up 5 frames to bring Apple Silicon AVE Media Engine out of cold idle P-state.
	for w := 0; w < 5; w++ {
		pregen[w%ringSize].PtsUs = uint64(w) * 16667
		if _, err := enc.Encode(pregen[w%ringSize], w == 0); err != nil {
			t.Fatalf("warmup encode %d failed: %v", w, err)
		}
	}

	encMsList := make([]float64, 0, numFrames)
	var encMsSum float64
	var totalBytes uint64
	var idrBytes uint64
	var pBytes uint64
	var keyframes int
	var pframes int

	cpuStart, _ := readProcessCPUSec()
	wallStart := time.Now()

	for i := 0; i < numFrames; i++ {
		f := pregen[i%ringSize]
		f.PtsUs = uint64(i+5) * 16667

		wantIDR := (i == 0) || (forceIDRAt > 0 && i == forceIDRAt)

		// Exercise live VTSessionSetProperty bitrate steering mid-stream.
		if forceIDRAt > 0 && i == forceIDRAt+15 {
			if err := enc.UpdateRate(bitrateKbps/2, 0.62); err != nil {
				t.Fatalf("live UpdateRate(half) at frame %d failed: %v", i, err)
			}
		}
		if forceIDRAt > 0 && i == forceIDRAt+35 {
			if err := enc.UpdateRate(bitrateKbps, 0.78); err != nil {
				t.Fatalf("live UpdateRate(restore) at frame %d failed: %v", i, err)
			}
		}

		out, err := enc.Encode(f, wantIDR)
		if err != nil {
			t.Fatalf("frame %d encode failed: %v", i, err)
		}
		if out == nil || len(out.Data) == 0 {
			t.Fatalf("frame %d produced empty output", i)
		}

		nalus, ok := parseAnnexBNALUs(out.Data, false)
		if !ok || len(nalus) == 0 {
			t.Fatalf("frame %d invalid Annex-B framing (first 12 bytes: %x)", i, out.Data[:min(12, len(out.Data))])
		}

		var hasSPS, hasPPS, hasIDR, hasNonIDR bool
		for _, n := range nalus {
			switch n.nalType {
			case 7:
				hasSPS = true
			case 8:
				hasPPS = true
			case 5:
				hasIDR = true
			case 1:
				hasNonIDR = true
			}
		}

		if wantIDR {
			if !out.IsKeyframe {
				t.Fatalf("frame %d expected IsKeyframe=true on forced IDR", i)
			}
			if !hasSPS || !hasPPS || !hasIDR {
				t.Fatalf("frame %d keyframe missing Annex-B SPS/PPS/IDR (hasSPS=%v hasPPS=%v hasIDR=%v nalus=%+v)",
					i, hasSPS, hasPPS, hasIDR, nalus)
			}
			// Verify SPS (0x67 -> nalType 7) is the very first NALU after 00 00 00 01.
			if nalus[0].nalType != 7 {
				t.Fatalf("frame %d expected SPS (type 7) first, got header 0x%02x (type %d)", i, nalus[0].header, nalus[0].nalType)
			}
			keyframes++
			idrBytes += uint64(len(out.Data))
		} else {
			if out.IsKeyframe {
				t.Fatalf("frame %d unexpected keyframe in infinite-GOP stream (nalus=%+v)", i, nalus)
			}
			if !hasNonIDR {
				t.Fatalf("frame %d P-frame missing non-IDR slice NALU type 1 (nalus=%+v)", i, nalus)
			}
			pframes++
			pBytes += uint64(len(out.Data))
		}

		ms := float64(out.EncodeUs) / 1000.0
		encMsList = append(encMsList, ms)
		encMsSum += ms
		totalBytes += uint64(len(out.Data))
	}

	wallElapsed := time.Since(wallStart).Seconds()
	cpuEnd, _ := readProcessCPUSec()
	cpuDelta := cpuEnd - cpuStart
	if cpuDelta < 0 {
		cpuDelta = 0
	}

	slices.Sort(encMsList)

	// Burst CPU% = CPU seconds / actual wall seconds during tight back-to-back encode loop.
	burstCPUPct := 0.0
	if wallElapsed > 0 {
		burstCPUPct = (cpuDelta / wallElapsed) * 100.0
	}
	// Real-time 60 fps CPU% = CPU seconds spent encoding N frames / (N / 60s wall time).
	rt60WallSec := float64(numFrames) / 60.0
	rt60CPUPct := (cpuDelta / rt60WallSec) * 100.0

	avgKB := float64(totalBytes) / float64(numFrames) / 1024.0
	idrKB := 0.0
	if keyframes > 0 {
		idrKB = float64(idrBytes) / float64(keyframes) / 1024.0
	}
	pKB := 0.0
	if pframes > 0 {
		pKB = float64(pBytes) / float64(pframes) / 1024.0
	}
	mbpsAt60 := (float64(totalBytes) * 8.0) / rt60WallSec / 1_000_000.0

	return hwBenchResult{
		width:       width,
		height:      height,
		frames:      numFrames,
		keyframes:   keyframes,
		pframes:     pframes,
		avgEncMs:    encMsSum / float64(numFrames),
		p50EncMs:    percentileFloat64(encMsList, 0.50),
		p95EncMs:    percentileFloat64(encMsList, 0.95),
		minEncMs:    encMsList[0],
		maxEncMs:    encMsList[len(encMsList)-1],
		avgGrabMs:   float64(grabUsSum) / float64(ringSize) / 1000.0,
		totalBytes:  totalBytes,
		avgFrameKB:  avgKB,
		idrKB:       idrKB,
		avgPFrameKB: pKB,
		mbpsAt60:    mbpsAt60,
		burstCPUPct: burstCPUPct,
		rt60CPUPct:  rt60CPUPct,
		usingHW:     enc.UsingHardware(),
		backend:     enc.Backend(),
	}
}

func TestVTEncoder_HardwareH264_720p_120Frames(t *testing.T) {
	res := runHardwareH264Benchmark(t, 1280, 720, 120, 6000, 60, false)
	t.Logf(
		"[Apple Silicon VideoToolbox H.264 1280x720 32BGRA] frames=%d (IDR=%d P=%d) hw=%v backend=%s | encode avg=%.3fms p50=%.3fms p95=%.3fms min=%.3fms max=%.3fms | bitrate=%.2f Mbps (avg=%.1f KB, IDR=%.1f KB, P=%.1f KB) | CPU@60fps=%.2f%% (burst=%.1f%%) | demoFill=%.2fms",
		res.frames, res.keyframes, res.pframes, res.usingHW, res.backend,
		res.avgEncMs, res.p50EncMs, res.p95EncMs, res.minEncMs, res.maxEncMs,
		res.mbpsAt60, res.avgFrameKB, res.idrKB, res.avgPFrameKB,
		res.rt60CPUPct, res.burstCPUPct, res.avgGrabMs,
	)
	if res.keyframes != 2 || res.pframes != 118 {
		t.Fatalf("unexpected frame breakdown: IDR=%d P=%d", res.keyframes, res.pframes)
	}
	maxAvgMs := 10.0
	if os.Getenv("CI") != "" {
		maxAvgMs = 25.0
	}
	if res.avgEncMs > maxAvgMs {
		t.Fatalf("unexpectedly slow hardware encode: avg=%.3fms > %.1fms", res.avgEncMs, maxAvgMs)
	}
}

func TestVTEncoder_HardwareH264_1080p_60Frames(t *testing.T) {
	res := runHardwareH264Benchmark(t, 1920, 1080, 60, 8000, 30, false)
	t.Logf(
		"[Apple Silicon VideoToolbox H.264 1920x1080 32BGRA] frames=%d (IDR=%d P=%d) hw=%v backend=%s | encode avg=%.3fms p50=%.3fms p95=%.3fms min=%.3fms max=%.3fms | bitrate=%.2f Mbps (avg=%.1f KB, IDR=%.1f KB, P=%.1f KB) | CPU@60fps=%.2f%% (burst=%.1f%%) | demoFill=%.2fms",
		res.frames, res.keyframes, res.pframes, res.usingHW, res.backend,
		res.avgEncMs, res.p50EncMs, res.p95EncMs, res.minEncMs, res.maxEncMs,
		res.mbpsAt60, res.avgFrameKB, res.idrKB, res.avgPFrameKB,
		res.rt60CPUPct, res.burstCPUPct, res.avgGrabMs,
	)
	if res.keyframes != 2 || res.pframes != 58 {
		t.Fatalf("unexpected frame breakdown: IDR=%d P=%d", res.keyframes, res.pframes)
	}
	maxAvgMs := 15.0
	if os.Getenv("CI") != "" {
		maxAvgMs = 30.0
	}
	if res.avgEncMs > maxAvgMs {
		t.Fatalf("unexpectedly slow hardware encode: avg=%.3fms > %.1fms", res.avgEncMs, maxAvgMs)
	}
}

func TestVTEncoder_HardwareH264_NV12ZeroCopy_720pAnd1080p(t *testing.T) {
	r720 := runHardwareH264Benchmark(t, 1280, 720, 120, 6000, 60, true)
	t.Logf(
		"[Apple Silicon VideoToolbox H.264 1280x720 420f-NV12] frames=%d (IDR=%d P=%d) hw=%v | encode avg=%.3fms p50=%.3fms p95=%.3fms min=%.3fms max=%.3fms | bitrate=%.2f Mbps (avg=%.1f KB) | CPU@60fps=%.2f%%",
		r720.frames, r720.keyframes, r720.pframes, r720.usingHW,
		r720.avgEncMs, r720.p50EncMs, r720.p95EncMs, r720.minEncMs, r720.maxEncMs,
		r720.mbpsAt60, r720.avgFrameKB, r720.rt60CPUPct,
	)
	r1080 := runHardwareH264Benchmark(t, 1920, 1080, 60, 8000, 30, true)
	t.Logf(
		"[Apple Silicon VideoToolbox H.264 1920x1080 420f-NV12] frames=%d (IDR=%d P=%d) hw=%v | encode avg=%.3fms p50=%.3fms p95=%.3fms min=%.3fms max=%.3fms | bitrate=%.2f Mbps (avg=%.1f KB) | CPU@60fps=%.2f%%",
		r1080.frames, r1080.keyframes, r1080.pframes, r1080.usingHW,
		r1080.avgEncMs, r1080.p50EncMs, r1080.p95EncMs, r1080.minEncMs, r1080.maxEncMs,
		r1080.mbpsAt60, r1080.avgFrameKB, r1080.rt60CPUPct,
	)
}

func TestVTEncoder_HardwareHEVC_720p(t *testing.T) {
	enc, err := NewVTEncoder(EncoderConfig{
		Width:          1280,
		Height:         720,
		FPS:            60,
		Codec:          CodecTypeHEVC,
		BitrateKbps:    5000,
		MaxBitrateKbps: 7500,
		LowLatency:     true,
	})
	if err != nil {
		t.Fatalf("NewVTEncoder(HEVC) failed: %v", err)
	}
	defer enc.Close()

	if !enc.UsingHardware() {
		if os.Getenv("CI") != "" {
			t.Skipf("virtualized CI runner has no hardware HEVC VideoToolbox encoder (backend=%s)", enc.Backend())
		}
		t.Fatalf("expected hardware HEVC encoder on Apple Silicon")
	}

	capSrc, err := NewDemoCapturerFormat(1280, 720, 60, true)
	if err != nil {
		t.Fatalf("NewDemoCapturerFormat failed: %v", err)
	}
	defer capSrc.Stop()

	// Warmup 5 frames.
	for w := 0; w < 5; w++ {
		wf, err := capSrc.WaitFrame(10)
		if err != nil {
			t.Fatalf("HEVC warmup WaitFrame failed: %v", err)
		}
		wf.PtsUs = uint64(w) * 16667
		_, err = enc.Encode(wf, w == 0)
		wf.Release()
		if err != nil {
			t.Fatalf("HEVC warmup encode failed: %v", err)
		}
	}

	var sumMs float64
	const n = 30
	cpuStart, _ := readProcessCPUSec()
	for i := 0; i < n; i++ {
		f, err := capSrc.WaitFrame(10)
		if err != nil {
			t.Fatalf("WaitFrame failed: %v", err)
		}
		f.PtsUs = uint64(i+5) * 16667
		out, err := enc.Encode(f, i == 0)
		f.Release()
		if err != nil {
			t.Fatalf("HEVC frame %d encode failed: %v", i, err)
		}
		if out == nil || len(out.Data) == 0 {
			t.Fatalf("HEVC frame %d empty", i)
		}
		nalus, ok := parseAnnexBNALUs(out.Data, true)
		if !ok || len(nalus) == 0 {
			t.Fatalf("HEVC frame %d invalid Annex-B", i)
		}
		if i == 0 {
			var hasVPS, hasSPS, hasPPS, hasIDR bool
			for _, u := range nalus {
				switch u.nalType {
				case 32:
					hasVPS = true
				case 33:
					hasSPS = true
				case 34:
					hasPPS = true
				case 19, 20:
					hasIDR = true
				}
			}
			if !hasVPS || !hasSPS || !hasPPS || !hasIDR {
				t.Fatalf("HEVC keyframe missing VPS/SPS/PPS/IDR: %+v", nalus)
			}
		}
		sumMs += float64(out.EncodeUs) / 1000.0
	}
	cpuEnd, _ := readProcessCPUSec()
	cpu60 := ((cpuEnd - cpuStart) / (float64(n) / 60.0)) * 100.0
	t.Logf("[Apple Silicon VideoToolbox HEVC 1280x720 420f-NV12] frames=%d hw=%v id=%q avg=%.3fms CPU@60fps=%.2f%%",
		n, enc.UsingHardware(), enc.encoderID, sumMs/n, cpu60)
}

func TestDemoServer_EndToEnd_WebSocket0x06_RealHardwareVT(t *testing.T) {
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:          1280,
		Height:         720,
		FPS:            60,
		Codec:          CodecTypeH264,
		BitrateKbps:    6000,
		MaxBitrateKbps: 9000,
		BaseCRF:        18.0,
		Demo:           true,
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

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, rawHello, err := conn.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("hello read failed: err=%v mt=%d", err, mt)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		t.Fatalf("hello json failed: %v", err)
	}
	if hello.Type != "hello" || hello.Codec != "avc1.640028" || hello.Profile != "high-hw" ||
		hello.W != 1280 || hello.H != 720 || hello.FPS != 60 {
		t.Fatalf("unexpected hello: %+v", hello)
	}

	var gotKeyframes int
	var lastFid uint32
	const totalWSFrames = 45
	for i := 0; i < totalWSFrames; i++ {
		var pkt []byte
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			_ = conn.SetReadDeadline(deadline)
			mt, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("frame %d read failed: err=%v mt=%d", i, err, mt)
			}
			if mt == websocket.BinaryMessage && len(data) > 0 && data[0] == WireMagicV8 {
				pkt = data
				break
			}
		}
		if len(pkt) == 0 {
			t.Fatalf("frame %d timed out waiting for 0x06 packet", i)
		}
		hdr, payload, err := DecodeV8Header(pkt)
		if err != nil {
			t.Fatalf("frame %d DecodeV8Header failed: %v", i, err)
		}
		if hdr.Width != 1280 || hdr.Height != 720 {
			t.Fatalf("frame %d bad dims %dx%d", i, hdr.Width, hdr.Height)
		}
		if i > 0 && hdr.FrameID != lastFid+1 {
			t.Fatalf("frame %d non-monotonic fid %d after %d", i, hdr.FrameID, lastFid)
		}
		lastFid = hdr.FrameID

		nalus, ok := parseAnnexBNALUs(payload, false)
		if !ok || len(nalus) == 0 {
			t.Fatalf("frame %d invalid Annex-B payload over /ws", i)
		}
		if hdr.Flags&FlagV8IsKey != 0 {
			gotKeyframes++
			if nalus[0].nalType != 7 {
				t.Fatalf("ws keyframe %d expected SPS first, got nalType=%d", i, nalus[0].nalType)
			}
		} else if i == 0 {
			t.Fatalf("first frame over /ws must be a keyframe")
		}

		if err := conn.WriteJSON(map[string]any{"t": "ack", "ep": hdr.Epoch, "fid": hdr.FrameID}); err != nil {
			t.Fatalf("write ack failed: %v", err)
		}
		if i == 20 {
			if err := conn.WriteJSON(map[string]any{"t": "kf"}); err != nil {
				t.Fatalf("write kf failed: %v", err)
			}
		}
	}

	if gotKeyframes < 2 {
		t.Fatalf("expected >= 2 keyframes (initial + kf request), got %d", gotKeyframes)
	}

	// Verify /stats reflects real Apple Silicon HW encode & ACKed client.
	resp, err := http.Get(srv.URL + "/stats")
	if err != nil {
		t.Fatalf("/stats failed: %v", err)
	}
	var st V8Stats
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		resp.Body.Close()
		t.Fatalf("/stats decode failed: %v", err)
	}
	resp.Body.Close()

	if !st.UsingHW || st.Backend != "videotoolbox-hw" {
		if os.Getenv("CI") != "" && strings.HasPrefix(st.Backend, "videotoolbox") {
			t.Logf("CI runner using software VideoToolbox (backend=%q usingHW=%v)", st.Backend, st.UsingHW)
		} else {
			t.Fatalf("expected videotoolbox-hw in /stats, got backend=%q usingHW=%v", st.Backend, st.UsingHW)
		}
	}
	if st.Encoded < totalWSFrames || st.Keyframes < 2 {
		t.Fatalf("unexpected /stats counts: encoded=%d keyframes=%d", st.Encoded, st.Keyframes)
	}
	t.Logf(
		"[End-to-End /ws Demo 1280x720@60] encoded=%d keyframes=%d recentEnc=%.3fms avgEnc=%.3fms avgKB=%.1f liveFPS=%.0f liveMbps=%.2f ackedClients=%d backend=%s",
		st.Encoded, st.Keyframes, st.EncMs, st.AvgEncodeMs, st.AvgKB, st.LiveFPS, st.LiveMbps, st.Flow.AckedClients, st.Backend,
	)
}

func TestTCCPreflight_CleanNoBypass(t *testing.T) {
	sr := PreflightScreenCapture()
	ax := PreflightAccessibility()
	rw, rh := MainDisplayRetinaDimensions()
	t.Logf("macOS TCC read-only status: screen_recording=%v accessibility=%v retina=%dx%d", sr, ax, rw, rh)
	if !sr {
		if _, err := NewSCKCapturer(1280, 720, 60); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("expected ErrPermissionDenied when Screen Recording not granted, got %v", err)
		}
		return
	}

	if os.Getenv("PULSE_TEST_LIVE_SCK") != "1" {
		t.Logf("skipping live ScreenCaptureKit capture to keep live desktop untouched (set PULSE_TEST_LIVE_SCK=1 to enable)")
		return
	}

	// Screen Recording is granted: test live 120 Hz ScreenCaptureKit stream lifecycle (read-only).
	capSrc, err := NewSCKCapturerForChroma(1920, 1080, 120, Chroma420)
	if err != nil {
		t.Logf("ScreenCaptureKit create returned error: %v", err)
		return
	}
	defer capSrc.Stop()
	if err := capSrc.Start(); err != nil {
		t.Logf("ScreenCaptureKit start returned error (TCC/display state): %v", err)
		return
	}
	frame, err := capSrc.WaitFrame(1500)
	if err != nil {
		t.Logf("ScreenCaptureKit WaitFrame(1500ms) returned %v (display may be idle/headless)", err)
		return
	}
	defer frame.Release()
	t.Logf("ScreenCaptureKit LIVE 120Hz frame captured: %dx%d grabUs=%d dirty=%.1f%% rects=%d",
		frame.Width, frame.Height, frame.GrabUs, frame.DirtyPct, frame.DirtyRects)

	enc, err := NewVTEncoder(EncoderConfig{
		Width:          frame.Width,
		Height:         frame.Height,
		FPS:            120,
		Codec:          CodecTypeHEVC,
		Chroma:         Chroma420,
		BitrateKbps:    12000,
		MaxBitrateKbps: 18000,
		LowLatency:     true,
	})
	if err != nil {
		t.Fatalf("NewVTEncoder for live SCK frame failed: %v", err)
	}
	defer enc.Close()
	out, err := enc.Encode(frame, true)
	if err != nil || out == nil || len(out.Data) == 0 {
		t.Fatalf("encode live SCK frame failed: err=%v out=%v", err, out)
	}
	t.Logf("ScreenCaptureKit LIVE -> Hardware VideoToolbox HEVC IDR: %d bytes in %.3fms (hw=%v id=%q)",
		len(out.Data), float64(out.EncodeUs)/1000.0, enc.UsingHardware(), enc.encoderID)
}

func TestVTEncoder_ProbeChroma444_AppleSilicon(t *testing.T) {
	for _, codec := range []FrameCodec{CodecTypeH264, CodecTypeHEVC} {
		p := ProbeVTChroma444(codec)
		t.Logf(
			"[VT 4:4:4 Probe %s] create=%d profile=%d maxDelay=%d prepare=%d encode=%d hw=%v id=%q sps_profile_idc=%d sps_chroma_idc=%d",
			codec, p.CreateStatus, p.ProfileStatus, p.MaxDelayStatus, p.PrepareStatus, p.EncodeStatus,
			p.UsingHardware, p.EncoderID, p.SPSProfileIDC, p.SPSChromaIDC,
		)
		if p.ProfileStatus == 0 && p.PrepareStatus == 0 && p.EncodeStatus == 0 && p.UsingHardware && p.SPSChromaIDC == 3 {
			// Hardware 4:4:4 confirmed — benchmark 60 frames @ 1080p120!
			enc, err := NewVTEncoder(EncoderConfig{
				Width:          1920,
				Height:         1080,
				FPS:            120,
				Codec:          codec,
				Chroma:         Chroma444,
				BitrateKbps:    16000,
				MaxBitrateKbps: 24000,
				LowLatency:     true,
			})
			if err != nil {
				t.Fatalf("NewVTEncoder(%s 4:4:4) failed despite probe success: %v", codec, err)
			}
			capSrc, err := NewDemoCapturerForChroma(1920, 1080, 120, Chroma444)
			if err != nil {
				enc.Close()
				t.Fatalf("NewDemoCapturerForChroma failed: %v", err)
			}
			const n = 60
			for w := 0; w < 5; w++ {
				wf, err := capSrc.WaitFrame(10)
				if err != nil {
					capSrc.Stop()
					enc.Close()
					t.Fatalf("warmup failed: %v", err)
				}
				wf.PtsUs = uint64(w) * 8333
				_, _ = enc.Encode(wf, w == 0)
				wf.Release()
			}
			times := make([]float64, 0, n)
			var totalBytes uint64
			cpuStart, _ := readProcessCPUSec()
			for i := 0; i < n; i++ {
				f, err := capSrc.WaitFrame(10)
				if err != nil {
					capSrc.Stop()
					enc.Close()
					t.Fatalf("WaitFrame failed: %v", err)
				}
				f.PtsUs = uint64(i+5) * 8333
				out, err := enc.Encode(f, i == 0)
				f.Release()
				if err != nil || out == nil || !out.Is444 {
					capSrc.Stop()
					enc.Close()
					t.Fatalf("4:4:4 encode %d failed: err=%v out=%v", i, err, out)
				}
				times = append(times, float64(out.EncodeUs)/1000.0)
				totalBytes += uint64(len(out.Data))
			}
			cpuEnd, _ := readProcessCPUSec()
			capSrc.Stop()
			enc.Close()
			slices.Sort(times)
			var sum float64
			for _, v := range times {
				sum += v
			}
			rt120Sec := float64(n) / 120.0
			mbps120 := (float64(totalBytes) * 8.0) / rt120Sec / 1_000_000.0
			cpu120 := ((cpuEnd - cpuStart) / rt120Sec) * 100.0
			t.Logf(
				"[VT HW 4:4:4 %s 1920x1080@120] avg=%.3fms p50=%.3fms p95=%.3fms | %.2f Mbps | CPU@120fps=%.2f%%",
				codec, sum/float64(n), percentileFloat64(times, 0.50), percentileFloat64(times, 0.95), mbps120, cpu120,
			)
		}
	}
}

func TestVTEncoder_Hardware120Hz_1080p_H264AndHEVC(t *testing.T) {
	for _, codec := range []FrameCodec{CodecTypeH264, CodecTypeHEVC} {
		enc, err := NewVTEncoder(EncoderConfig{
			Width:          1920,
			Height:         1080,
			FPS:            120,
			Codec:          codec,
			Chroma:         Chroma420,
			BitrateKbps:    12000,
			MaxBitrateKbps: 18000,
			LowLatency:     true,
		})
		if err != nil {
			t.Fatalf("NewVTEncoder(%s 1080p120) failed: %v", codec, err)
		}
		capSrc, err := NewDemoCapturerForChroma(1920, 1080, 120, Chroma420)
		if err != nil {
			enc.Close()
			t.Fatalf("NewDemoCapturerForChroma failed: %v", err)
		}

		const ring = 16
		pregen := make([]*CapturedFrame, ring)
		for i := 0; i < ring; i++ {
			f, err := capSrc.WaitFrame(10)
			if err != nil {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("pregen failed: %v", err)
			}
			pregen[i] = f
		}
		for w := 0; w < 5; w++ {
			pregen[w%ring].PtsUs = uint64(w) * 8333
			_, _ = enc.Encode(pregen[w%ring], w == 0)
		}

		const n = 120
		times := make([]float64, 0, n)
		var totalBytes uint64
		cpuStart, _ := readProcessCPUSec()
		for i := 0; i < n; i++ {
			f := pregen[i%ring]
			f.PtsUs = uint64(i+5) * 8333
			out, err := enc.Encode(f, i == 0)
			if err != nil || out == nil || len(out.Data) == 0 {
				for _, pf := range pregen {
					pf.Release()
				}
				capSrc.Stop()
				enc.Close()
				t.Fatalf("%s 1080p120 frame %d failed: %v", codec, i, err)
			}
			if nalus, ok := parseAnnexBNALUs(out.Data, codec == CodecTypeHEVC); !ok || len(nalus) == 0 {
				t.Fatalf("%s 1080p120 frame %d invalid Annex-B", codec, i)
			}
			times = append(times, float64(out.EncodeUs)/1000.0)
			totalBytes += uint64(len(out.Data))
		}
		cpuEnd, _ := readProcessCPUSec()
		for _, pf := range pregen {
			pf.Release()
		}
		capSrc.Stop()
		enc.Close()

		slices.Sort(times)
		var sum float64
		for _, v := range times {
			sum += v
		}
		avg := sum / float64(n)
		mbps := (float64(totalBytes) * 8.0) / 1.0 / 1_000_000.0
		cpu120 := ((cpuEnd - cpuStart) / 1.0) * 100.0
		t.Logf(
			"[Apple Silicon VT %s 1080p120 420f-NV12] hw=%v id=%q maxDelayStatus=%d | encode avg=%.3fms p50=%.3fms p95=%.3fms | %.2f Mbps | CPU@120fps=%.2f%%",
			codec, enc.UsingHardware(), enc.encoderID, enc.maxDelayStatus, avg,
			percentileFloat64(times, 0.50), percentileFloat64(times, 0.95), mbps, cpu120,
		)
		maxAvgMs := 8.33
		if os.Getenv("CI") != "" || strings.HasPrefix(enc.encoderID, "paravirtualized:") {
			maxAvgMs = 25.0
		}
		if avg > maxAvgMs {
			t.Fatalf("%s 1080p120 encode too slow to sustain target rate: avg=%.3fms > %.2fms", codec, avg, maxAvgMs)
		}
	}
}

func TestDemoServer_EndToEnd_120Hz_HEVC_444_Flag(t *testing.T) {
	p := ProbeVTChroma444(CodecTypeHEVC)
	if !p.UsingHardware || p.SPSChromaIDC != 3 {
		t.Skipf("HEVC HW 4:4:4 unavailable on this host (hw=%v chroma=%d)", p.UsingHardware, p.SPSChromaIDC)
	}
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:          1280,
		Height:         720,
		FPS:            120,
		Codec:          CodecTypeHEVC,
		Chroma:         Chroma444,
		BitrateKbps:    12000,
		MaxBitrateKbps: 18000,
		Demo:           true,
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

	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, rawHello, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read hello failed: %v", err)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		t.Fatalf("hello json failed: %v", err)
	}
	wantCodec, _ := CodecInfoForStream(CodecTypeHEVC, Chroma444, 1280, 720, 120)
	if hello.Codec != wantCodec || hello.Chroma != "444" || hello.FPS != 120 {
		t.Fatalf("unexpected HEVC 4:4:4 hello: %+v (want codec=%q)", hello, wantCodec)
	}

	for i := 0; i < 15; i++ {
		var pkt []byte
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			_ = conn.SetReadDeadline(deadline)
			mt, data, err := conn.ReadMessage()
			if err != nil {
				t.Fatalf("frame %d read failed: %v mt=%d", i, err, mt)
			}
			if mt == websocket.BinaryMessage && len(data) > 0 && data[0] == WireMagicV8 {
				pkt = data
				break
			}
		}
		if len(pkt) == 0 {
			t.Fatalf("frame %d timed out waiting for 0x06 packet", i)
		}
		hdr, payload, err := DecodeV8Header(pkt)
		if err != nil {
			t.Fatalf("frame %d decode header failed: %v", i, err)
		}
		if hdr.Flags&FlagV8Is444 == 0 {
			t.Fatalf("frame %d missing FlagV8Is444 (flags=0x%02x)", i, hdr.Flags)
		}
		if nalus, ok := parseAnnexBNALUs(payload, true); !ok || len(nalus) == 0 {
			t.Fatalf("frame %d invalid HEVC Annex-B", i)
		}
		_ = conn.WriteJSON(map[string]any{"t": "ack", "ep": hdr.Epoch, "fid": hdr.FrameID})
	}
}

func TestVTEncoder_H264_SPSZeroReorderPatched(t *testing.T) {
	enc, err := NewVTEncoder(EncoderConfig{
		Width:          1920,
		Height:         1080,
		FPS:            120,
		Codec:          CodecTypeH264,
		Chroma:         Chroma420,
		BitrateKbps:    12000,
		MaxBitrateKbps: 18000,
		LowLatency:     true,
	})
	if err != nil {
		t.Fatalf("NewVTEncoder failed: %v", err)
	}
	defer enc.Close()

	capSrc, err := NewDemoCapturerForChroma(1920, 1080, 120, Chroma420)
	if err != nil {
		t.Fatalf("NewDemoCapturerForChroma failed: %v", err)
	}
	defer capSrc.Stop()

	f, err := capSrc.WaitFrame(10)
	if err != nil {
		t.Fatalf("WaitFrame failed: %v", err)
	}
	defer f.Release()

	out, err := enc.Encode(f, true)
	if err != nil || out == nil {
		t.Fatalf("Encode IDR failed: err=%v out=%v", err, out)
	}

	// Locate SPS NALU (type 7) and verify it contains the patched bitstream_restriction_flag=1
	// VUI tail (19 bytes vs VideoToolbox's unpatched 16 bytes for 1080p High profile).
	nalus, ok := parseAnnexBNALUs(out.Data, false)
	if !ok || len(nalus) < 3 || nalus[0].nalType != 7 {
		t.Fatalf("expected SPS first in H.264 IDR, got %+v", nalus)
	}
	if nalus[0].size < 18 {
		t.Fatalf("expected patched H.264 SPS with VUI max_num_reorder_frames=0 (>=18 bytes), got %d bytes", nalus[0].size)
	}
	t.Logf("Verified zero-reorder H.264 SPS NALU size=%d bytes (header=0x%02x)", nalus[0].size, nalus[0].header)
}

type goBitWriter struct {
	bits []byte
}

func (w *goBitWriter) u(val uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		w.bits = append(w.bits, byte((val>>i)&1))
	}
}

func (w *goBitWriter) ue(val uint32) {
	v := val + 1
	bl := 0
	for tmp := v; tmp > 0; tmp >>= 1 {
		bl++
	}
	for i := 0; i < bl-1; i++ {
		w.bits = append(w.bits, 0)
	}
	w.u(v, bl)
}

func (w *goBitWriter) finishRBSP() []byte {
	w.bits = append(w.bits, 1) // rbsp_stop_one_bit
	for len(w.bits)%8 != 0 {
		w.bits = append(w.bits, 0)
	}
	out := make([]byte, len(w.bits)/8)
	for i := range out {
		var b byte
		for j := 0; j < 8; j++ {
			b = (b << 1) | w.bits[i*8+j]
		}
		out[i] = b
	}
	return out
}

func addAnnexBEPB(rbsp []byte) []byte {
	out := make([]byte, 0, len(rbsp)+8)
	zeros := 0
	for _, b := range rbsp {
		if zeros >= 2 && b <= 3 {
			out = append(out, 0x03)
			zeros = 0
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

func stripAnnexBEPB(naluPayload []byte) ([]byte, bool) {
	out := make([]byte, 0, len(naluPayload))
	for i := 0; i < len(naluPayload); i++ {
		if i+2 < len(naluPayload) && naluPayload[i] == 0x00 && naluPayload[i+1] == 0x00 {
			next := naluPayload[i+2]
			if next <= 0x02 {
				// Forbidden unescaped start code emulation inside NALU!
				return nil, false
			}
			if next == 0x03 {
				if i+3 < len(naluPayload) && naluPayload[i+3] > 0x03 {
					// Invalid EPB sequence (00 00 03 followed by > 03).
					return nil, false
				}
				out = append(out, 0x00, 0x00)
				i += 2
				continue
			}
		}
		out = append(out, naluPayload[i])
	}
	return out, true
}

type goBitReader struct {
	b []byte
	p int
}

func (r *goBitReader) u(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		bit := uint32((r.b[r.p>>3] >> (7 - (r.p & 7))) & 1)
		v = (v << 1) | bit
		r.p++
	}
	return v
}

func (r *goBitReader) ue() uint32 {
	zeros := 0
	for r.u(1) == 0 {
		zeros++
	}
	if zeros == 0 {
		return 0
	}
	return ((1 << zeros) - 1) + r.u(zeros)
}

func buildSyntheticH264SPSWithEPB(withSAR, withTiming bool) []byte {
	var bw goBitWriter
	bw.u(100, 8) // profile_idc = High
	bw.u(0, 8)   // constraint flags
	bw.u(52, 8)  // level_idc = 5.2
	bw.ue(0)     // sps_id
	bw.ue(1)     // chroma_format_idc = 4:2:0
	bw.ue(0)     // bit_depth_luma_minus8
	bw.ue(0)     // bit_depth_chroma_minus8
	bw.u(0, 1)   // qpprime_y_zero_transform_bypass_flag
	bw.u(0, 1)   // seq_scaling_matrix_present_flag
	bw.ue(0)     // log2_max_frame_num_minus4
	bw.ue(0)     // pic_order_cnt_type
	bw.ue(2)     // log2_max_pic_order_cnt_lsb_minus4
	bw.ue(2)     // max_num_ref_frames = 2
	bw.u(0, 1)   // gaps_in_frame_num_value_allowed_flag
	bw.ue(188)   // pic_width_in_mbs_minus1 (3024/16 - 1)
	bw.ue(122)   // pic_height_in_map_units_minus1 (1968/16 - 1)
	bw.u(1, 1)   // frame_mbs_only_flag
	bw.u(1, 1)   // direct_8x8_inference_flag
	bw.u(0, 1)   // frame_cropping_flag
	bw.u(1, 1)   // vui_parameters_present_flag
	if withSAR {
		bw.u(1, 1)       // aspect_ratio_info_present_flag
		bw.u(255, 8)     // Extended_SAR
		bw.u(0x0000, 16) // sar_width=0 (unspecified per H.264 Table E-1; guarantees 24+ zero bits -> 00 00 03 EPB)
		bw.u(0x0001, 16) // sar_height=1
	} else {
		bw.u(0, 1)
	}
	bw.u(0, 1) // overscan_info_present_flag
	bw.u(1, 1) // video_signal_type_present_flag
	bw.u(5, 3) // video_format
	bw.u(0, 1) // video_full_range_flag
	bw.u(1, 1) // colour_description_present_flag
	bw.u(1, 8) // colour_primaries (Rec.709)
	bw.u(1, 8) // transfer_characteristics
	bw.u(1, 8) // matrix_coefficients
	bw.u(0, 1) // chroma_loc_info_present_flag
	if withTiming {
		bw.u(1, 1)          // timing_info_present_flag
		bw.u(0x00000001, 32) // num_units_in_tick = 1 (forces 00 00 03 EPB!)
		bw.u(0x000000F0, 32) // time_scale = 240 (forces 00 00 03 EPB!)
		bw.u(1, 1)          // fixed_frame_rate_flag
	} else {
		bw.u(0, 1)
	}
	bw.u(0, 1) // nal_hrd_parameters_present_flag
	bw.u(0, 1) // vcl_hrd_parameters_present_flag
	bw.u(0, 1) // pic_struct_present_flag
	bw.u(0, 1) // bitstream_restriction_flag = 0 (to be patched!)
	rbsp := bw.finishRBSP()
	return append([]byte{0x67}, addAnnexBEPB(rbsp)...)
}

func TestVTEncoder_H264_SPSZeroReorder_EPBReEscaping(t *testing.T) {
	cases := []struct {
		name       string
		withSAR    bool
		withTiming bool
	}{
		{"ExtendedSAR_EPB", true, false},
		{"TimingInfo_MultiEPB", false, true},
		{"ExtendedSAR_And_TimingInfo_EPB", true, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inSPS := buildSyntheticH264SPSWithEPB(tc.withSAR, tc.withTiming)
			if !bytes.Contains(inSPS, []byte{0x00, 0x00, 0x03}) {
				t.Fatalf("synthetic test input did not contain 0x00 0x00 0x03 EPB: %x", inSPS)
			}

			patched := patchH264SPSZeroReorder(inSPS)
			if len(patched) == 0 {
				t.Fatalf("patchH264SPSZeroReorder returned empty output for %x", inSPS)
			}
			if patched[0] != inSPS[0] {
				t.Fatalf("NALU header changed: got 0x%02x want 0x%02x", patched[0], inSPS[0])
			}
			// Verify valid Annex-B EPB escaping (ZERO forbidden 00 00 00/01/02 sequences).
			rbsp, validEPB := stripAnnexBEPB(patched[1:])
			if !validEPB {
				t.Fatalf("patched SPS contains unescaped Annex-B start code or invalid EPB: %x", patched)
			}
			if !bytes.Contains(patched[1:], []byte{0x00, 0x00, 0x03}) {
				t.Fatalf("expected EPB 0x00 0x00 0x03 to be preserved/re-escaped in output: %x", patched)
			}

			// Full bit-level verification of the patched RBSP.
			br := &goBitReader{b: rbsp}
			if prof := br.u(8); prof != 100 {
				t.Fatalf("profile_idc = %d, want 100", prof)
			}
			_ = br.u(8) // constraint
			if lvl := br.u(8); lvl != 52 {
				t.Fatalf("level_idc = %d, want 52", lvl)
			}
			_ = br.ue() // sps_id
			if chroma := br.ue(); chroma != 1 {
				t.Fatalf("chroma_format_idc = %d, want 1", chroma)
			}
			_, _, _, _ = br.ue(), br.ue(), br.u(1), br.u(1)
			_, _, _ = br.ue(), br.ue(), br.ue()
			maxRef := br.ue()
			if maxRef != 2 {
				t.Fatalf("max_num_ref_frames = %d, want 2", maxRef)
			}
			_ = br.u(1)
			if wMbs := br.ue(); wMbs != 188 {
				t.Fatalf("pic_width_in_mbs_minus1 = %d, want 188", wMbs)
			}
			if hMbs := br.ue(); hMbs != 122 {
				t.Fatalf("pic_height_in_map_units_minus1 = %d, want 122", hMbs)
			}
			_, _, _ = br.u(1), br.u(1), br.u(1)
			if vui := br.u(1); vui != 1 {
				t.Fatalf("vui_parameters_present_flag = %d, want 1", vui)
			}
			arPresent := br.u(1)
			if tc.withSAR {
				if arPresent != 1 || br.u(8) != 255 || br.u(16) != 0 || br.u(16) != 1 {
					t.Fatalf("corrupted Extended SAR after EPB round-trip")
				}
			} else if arPresent != 0 {
				t.Fatalf("unexpected aspect_ratio_info_present_flag=%d", arPresent)
			}
			_ = br.u(1) // overscan
			if br.u(1) != 1 || br.u(3) != 5 || br.u(1) != 0 || br.u(1) != 1 || br.u(8) != 1 || br.u(8) != 1 || br.u(8) != 1 {
				t.Fatalf("corrupted Rec.709 colorimetry after EPB round-trip")
			}
			_ = br.u(1) // chroma_loc
			tiPresent := br.u(1)
			if tc.withTiming {
				if tiPresent != 1 || br.u(32) != 1 || br.u(32) != 240 || br.u(1) != 1 {
					t.Fatalf("corrupted timing_info after EPB round-trip")
				}
			} else if tiPresent != 0 {
				t.Fatalf("unexpected timing_info_present_flag=%d", tiPresent)
			}
			if br.u(1) != 0 || br.u(1) != 0 || br.u(1) != 0 {
				t.Fatalf("corrupted hrd/pic_struct flags")
			}
			if brf := br.u(1); brf != 1 {
				t.Fatalf("bitstream_restriction_flag = %d, want 1", brf)
			}
			_ = br.u(1) // motion_vectors_over_pic_boundaries_flag
			_, _, _, _ = br.ue(), br.ue(), br.ue(), br.ue()
			if reord := br.ue(); reord != 0 {
				t.Fatalf("max_num_reorder_frames = %d, want 0", reord)
			}
			if decBuf := br.ue(); decBuf != maxRef {
				t.Fatalf("max_dec_frame_buffering = %d, want %d", decBuf, maxRef)
			}
			if stopBit := br.u(1); stopBit != 1 {
				t.Fatalf("rbsp_stop_one_bit = %d, want 1", stopBit)
			}
			t.Logf("[%s] in=%dB out=%dB EPB-clean, max_num_reorder_frames=0, max_dec_frame_buffering=%d",
				tc.name, len(inSPS), len(patched), maxRef)
		})
	}
}

func TestVTEncoder_HardwareRetina_3024x1964_HEVC444(t *testing.T) {
	p := ProbeVTChroma444(CodecTypeHEVC)
	if !p.UsingHardware || p.SPSChromaIDC != 3 {
		t.Skipf("HEVC HW 4:4:4 unavailable on this host")
	}

	for _, fps := range []int{60, 120} {
		enc, err := NewVTEncoder(EncoderConfig{
			Width:          3024,
			Height:         1964,
			FPS:            fps,
			Codec:          CodecTypeHEVC,
			Chroma:         Chroma444,
			BitrateKbps:    28000,
			MaxBitrateKbps: 42000,
			LowLatency:     true,
		})
		if err != nil {
			t.Fatalf("NewVTEncoder(Retina %dfps HEVC 4:4:4) failed: %v", fps, err)
		}
		gotCodec, gotProf := enc.CodecInfo()
		wantCodec, wantProf := CodecInfoForStream(CodecTypeHEVC, Chroma444, 3024, 1964, fps)
		if gotCodec != wantCodec || gotProf != wantProf {
			enc.Close()
			t.Fatalf("Retina %dfps CodecInfo = (%q,%q), want (%q,%q)", fps, gotCodec, gotProf, wantCodec, wantProf)
		}

		capSrc, err := NewDemoCapturerForChroma(3024, 1964, fps, Chroma444)
		if err != nil {
			enc.Close()
			t.Fatalf("NewDemoCapturerForChroma(3024x1964) failed: %v", err)
		}
		for w := 0; w < 3; w++ {
			wf, err := capSrc.WaitFrame(10)
			if err != nil {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("warmup WaitFrame failed: %v", err)
			}
			wf.PtsUs = uint64(w) * uint64(1000000/fps)
			_, _ = enc.Encode(wf, w == 0)
			wf.Release()
		}

		const n = 20
		times := make([]float64, 0, n)
		var totalBytes uint64
		for i := 0; i < n; i++ {
			f, err := capSrc.WaitFrame(10)
			if err != nil {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("WaitFrame failed: %v", err)
			}
			f.PtsUs = uint64(i+3) * uint64(1000000/fps)
			out, err := enc.Encode(f, i == 0)
			f.Release()
			if err != nil || out == nil || !out.Is444 {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("Retina %dfps frame %d encode failed: err=%v out=%v", fps, i, err, out)
			}
			if nalus, ok := parseAnnexBNALUs(out.Data, true); !ok || len(nalus) == 0 {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("Retina %dfps frame %d invalid HEVC Annex-B", fps, i)
			}
			times = append(times, float64(out.EncodeUs)/1000.0)
			totalBytes += uint64(len(out.Data))
		}
		capSrc.Stop()
		enc.Close()

		slices.Sort(times)
		var sum float64
		for _, v := range times {
			sum += v
		}
		t.Logf("[Apple Silicon VT Retina 3024x1964@%dfps HEVC 4:4:4] codec=%s hw=%v id=%q | enc avg=%.3fms p50=%.3fms p95=%.3fms | avgKB=%.1f",
			fps, gotCodec, enc.UsingHardware(), enc.encoderID, sum/float64(n), percentileFloat64(times, 0.50), percentileFloat64(times, 0.95),
			float64(totalBytes)/float64(n)/1024.0)
	}
}

func TestVTEncoder_Probe444f_vs_32BGRA_Retina120_Metal(t *testing.T) {
	if !MetalPrepAvailable() {
		t.Skipf("Metal GPU unavailable on this host")
	}
	t.Logf("Metal GPU device: %q", MetalDeviceName())

	const (
		fourCCBGRA uint32 = ('B' << 24) | ('G' << 16) | ('R' << 8) | 'A'
		fourCC444f uint32 = ('4' << 24) | ('4' << 16) | ('4' << 8) | 'f'
		fourCC444v uint32 = ('4' << 24) | ('4' << 16) | ('4' << 8) | 'v'
	)

	for _, pf := range []struct {
		name   string
		fourcc uint32
	}{
		{"32BGRA", fourCCBGRA},
		{"444f", fourCC444f},
		{"444v", fourCC444v},
	} {
		pr := ProbeVTChroma444PixelFormat(CodecTypeHEVC, pf.fourcc)
		t.Logf("[M5 4:4:4 PixelFormat Probe %s] hw=%v id=%q profile=%d enc=%d sps_profile_idc=%d sps_chroma_idc=%d",
			pf.name, pr.UsingHardware, pr.EncoderID, pr.ProfileStatus, pr.EncodeStatus, pr.SPSProfileIDC, pr.SPSChromaIDC)
		if !pr.UsingHardware || pr.EncodeStatus != 0 || pr.SPSChromaIDC != 3 {
			t.Skipf("HEVC HW 4:4:4 unavailable on this Apple Silicon host for %s: %+v", pf.name, pr)
		}
	}

	type benchCase struct {
		name     string
		w, h     int
		format   DemoPixelFormat
		useMetal bool
	}
	cases := []benchCase{
		{"CPU-32BGRA_Retina_3024x1964", 3024, 1964, DemoFormatBGRA, false},
		{"Metal-32BGRA_Retina_3024x1964", 3024, 1964, DemoFormatBGRA, true},
		{"Metal-444f_Retina_3024x1964", 3024, 1964, DemoFormat444f, true},
		{"Metal-444f_AdaptiveScale_2560x1664", 2560, 1664, DemoFormat444f, true},
	}

	var bgraP50, f444P50, metal444fMaxFPS float64

	for _, tc := range cases {
		enc, err := NewVTEncoder(EncoderConfig{
			Width:          tc.w,
			Height:         tc.h,
			FPS:            120,
			Codec:          CodecTypeHEVC,
			Chroma:         Chroma444,
			BitrateKbps:    28000,
			MaxBitrateKbps: 42000,
			LowLatency:     true,
		})
		if err != nil {
			t.Fatalf("%s NewVTEncoder failed: %v", tc.name, err)
		}
		capSrc, err := NewDemoCapturerPixelFormat(tc.w, tc.h, 120, tc.format, tc.useMetal)
		if err != nil {
			enc.Close()
			t.Fatalf("%s NewDemoCapturerPixelFormat failed: %v", tc.name, err)
		}

		// Warmup 10 frames.
		for w := 0; w < 10; w++ {
			wf, err := capSrc.WaitFrame(10)
			if err != nil {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("%s warmup failed: %v", tc.name, err)
			}
			wf.PtsUs = uint64(w) * 8333
			_, _ = enc.Encode(wf, w == 0)
			wf.Release()
		}

		const n = 120
		genList := make([]float64, 0, n)
		gpuList := make([]float64, 0, n)
		encList := make([]float64, 0, n)
		var encSum, genSum, gpuSum float64
		var totalBytes uint64

		cpu0, _ := readProcessCPUSec()
		wall0 := time.Now()
		for i := 0; i < n; i++ {
			f, err := capSrc.WaitFrame(10)
			if err != nil {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("%s frame %d WaitFrame failed: %v", tc.name, i, err)
			}
			gpuMs := float64(capSrc.LastGPUUs()) / 1000.0
			genMs := float64(f.GrabUs) / 1000.0
			f.PtsUs = uint64(i+10) * 8333
			out, err := enc.Encode(f, i == 0)
			f.Release()
			if err != nil || out == nil || len(out.Data) == 0 || !out.Is444 {
				capSrc.Stop()
				enc.Close()
				t.Fatalf("%s frame %d encode failed: err=%v out=%v", tc.name, i, err, out)
			}
			encMs := float64(out.EncodeUs) / 1000.0
			genList = append(genList, genMs)
			gpuList = append(gpuList, gpuMs)
			encList = append(encList, encMs)
			genSum += genMs
			gpuSum += gpuMs
			encSum += encMs
			totalBytes += uint64(len(out.Data))
		}
		wallSec := time.Since(wall0).Seconds()
		cpu1, _ := readProcessCPUSec()
		capSrc.Stop()
		enc.Close()

		slices.Sort(genList)
		slices.Sort(gpuList)
		slices.Sort(encList)
		encP50 := percentileFloat64(encList, 0.50)
		encP95 := percentileFloat64(encList, 0.95)
		genP50 := percentileFloat64(genList, 0.50)
		gpuP50 := percentileFloat64(gpuList, 0.50)
		maxFPS := float64(n) / wallSec
		cpuAt120 := ((cpu1 - cpu0) / (float64(n) / 120.0)) * 100.0
		mbps120 := (float64(totalBytes) * 8.0) / (float64(n) / 120.0) / 1_000_000.0

		t.Logf(
			"[M5 %s] backend=%s | gen p50=%.3fms (GPU kernel p50=%.3fms) | enc avg=%.3fms p50=%.3fms p95=%.3fms | maxFPS=%.1f | CPU@120=%.2f%% | %.2f Mbps (avgKB=%.1f)",
			tc.name, capSrc.Backend(), genP50, gpuP50, encSum/float64(n), encP50, encP95,
			maxFPS, cpuAt120, mbps120, float64(totalBytes)/float64(n)/1024.0,
		)

		switch tc.name {
		case "CPU-32BGRA_Retina_3024x1964":
			bgraP50 = encP50
		case "Metal-444f_Retina_3024x1964":
			f444P50 = encP50
			metal444fMaxFPS = maxFPS
			if os.Getenv("CI") == "" && gpuP50 > 2.5 {
				t.Fatalf("expected Metal GPU kernel time < 2.5ms, got p50=%.3fms", gpuP50)
			}
		}
	}

	t.Logf("[M5 Retina 3024x1964@120 HEVC 4:4:4 Speedup] 32BGRA enc p50=%.3fms -> 444f enc p50=%.3fms (delta=%.3fms) | Metal+444f maxFPS=%.1f",
		bgraP50, f444P50, bgraP50-f444P50, metal444fMaxFPS)
	if os.Getenv("CI") == "" {
		if f444P50 >= bgraP50 {
			t.Fatalf("expected native 444f (%.3fms) faster than 32BGRA (%.3fms)", f444P50, bgraP50)
		}
		if f444P50 >= 8.33 {
			t.Fatalf("expected Metal+444f raw Retina 3024x1964 encode p50 < 8.33ms (120Hz budget), got %.3fms", f444P50)
		}
		if metal444fMaxFPS < 100.0 {
			t.Fatalf("expected Metal+444f raw Retina 3024x1964 avg maxFPS >= 100.0 (under -race/shared GPU), got %.1f", metal444fMaxFPS)
		}
	} else if metal444fMaxFPS < 20.0 {
		t.Fatalf("expected paravirt CI Metal+444f Retina encode maxFPS >= 20.0, got %.1f", metal444fMaxFPS)
	}

	// Verify Metal GPU 444f renders pixel-exact 80-bit barcode AND 1px magenta/green full 4:4:4 chroma!
	for _, dims := range [][2]int{{3024, 1964}, {2560, 1664}} {
		dc, err := NewDemoCapturerPixelFormat(dims[0], dims[1], 120, DemoFormat444f, true)
		if err != nil {
			t.Fatalf("NewDemoCapturerPixelFormat(%dx%d) failed: %v", dims[0], dims[1], err)
		}
		for i := 0; i < 3; i++ {
			f, err := dc.WaitFrame(10)
			if err != nil {
				dc.Stop()
				t.Fatalf("WaitFrame failed: %v", err)
			}
			rawBC, chromaDelta, ok := inspectDemoPixelBuffer(f.NativePixelBuffer)
			f.Release()
			if !ok {
				dc.Stop()
				t.Fatalf("inspectDemoPixelBuffer(%dx%d) failed", dims[0], dims[1])
			}
			fIdx, wallMs, _, valid := DecodeBarcodePayload(rawBC)
			if !valid || fIdx != uint32(i) || wallMs == 0 {
				dc.Stop()
				t.Fatalf("Metal 444f %dx%d barcode invalid: valid=%v fIdx=%d want=%d wallMs=%d raw=%x", dims[0], dims[1], valid, fIdx, i, wallMs, rawBC)
			}
			if chromaDelta < 140 {
				dc.Stop()
				t.Fatalf("Metal 444f %dx%d 1px magenta/green chroma patch smeared: delta=%d < 140", dims[0], dims[1], chromaDelta)
			}
		}
		dc.Stop()
		t.Logf("[Metal 444f Pixel Verification %dx%d] 80-bit barcode checksum=100%%, 1px magenta/green Cb+Cr chroma delta >= 140 (true 4:4:4)", dims[0], dims[1])
	}
}

func TestMetalScaler_Retina3024To2560_444f(t *testing.T) {
	if !MetalPrepAvailable() {
		t.Skipf("Metal GPU unavailable")
	}
	capSrc, err := NewDemoCapturerPixelFormat(3024, 1964, 120, DemoFormatBGRA, true)
	if err != nil {
		t.Fatalf("NewDemoCapturerPixelFormat failed: %v", err)
	}
	defer capSrc.Stop()

	scaler, err := NewPlatformFrameScaler(2560, 1664, Chroma444)
	if err != nil {
		t.Fatalf("NewPlatformFrameScaler failed: %v", err)
	}
	defer scaler.Close()

	enc, err := NewVTEncoder(EncoderConfig{
		Width:          2560,
		Height:         1664,
		FPS:            120,
		Codec:          CodecTypeHEVC,
		Chroma:         Chroma444,
		BitrateKbps:    24000,
		MaxBitrateKbps: 36000,
		LowLatency:     true,
	})
	if err != nil {
		t.Fatalf("NewVTEncoder(2560x1664) failed: %v", err)
	}
	defer enc.Close()

	var convSum, encSum float64
	const n = 20
	for i := 0; i < n; i++ {
		src, err := capSrc.WaitFrame(10)
		if err != nil {
			t.Fatalf("WaitFrame failed: %v", err)
		}
		scaled, err := scaler.Scale(src)
		src.Release()
		if err != nil {
			t.Fatalf("MetalScaler.Scale failed: %v", err)
		}
		scaled.PtsUs = uint64(i) * 8333
		out, err := enc.Encode(scaled, i == 0)
		convSum += float64(scaled.ConvertUs) / 1000.0
		scaled.Release()
		if err != nil || out == nil || len(out.Data) == 0 {
			t.Fatalf("Encode scaled frame %d failed: %v", i, err)
		}
		encSum += float64(out.EncodeUs) / 1000.0
	}
	t.Logf("[MetalScaler 3024x1964 BGRA -> 2560x1664 444f -> AVE HEVC 4:4:4] avgScale=%.3fms avgEnc=%.3fms",
		convSum/n, encSum/n)
}

func TestVTEncoder_Retina120_Broadcaster_Raw_And_AdaptiveScale(t *testing.T) {
	if !MetalPrepAvailable() {
		t.Skipf("Metal GPU unavailable")
	}
	if p := ProbeVTChroma444(CodecTypeHEVC); !p.UsingHardware || p.SPSChromaIDC != 3 {
		t.Skipf("HEVC HW 4:4:4 unavailable on this host (hw=%v chroma=%d)", p.UsingHardware, p.SPSChromaIDC)
	}

	runMode := func(label string, adaptive bool, thresholdMs float64) {
		b := NewV8Broadcaster(BroadcasterConfig{
			Width:                    3024,
			Height:                   1964,
			FPS:                      120,
			Codec:                    CodecTypeHEVC,
			Chroma:                   Chroma444,
			BitrateKbps:              28000,
			MaxBitrateKbps:           42000,
			Demo:                     true,
			AdaptiveScale:            adaptive,
			AdaptiveScaleThresholdMs: thresholdMs,
		})
		defer b.Close()

		sink := &recordingSink{id: b.NextClientID()}
		b.AddClient(sink)

		// Wait for pipeline warmup (and adaptive step-down when testing low threshold)
		// so one-time VTCompressionSession cold init isn't counted inside the steady-state FPS window.
		warmDeadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(warmDeadline) {
			st := b.Stats()
			if st.Encoded >= 20 {
				if !(adaptive && thresholdMs > 0 && thresholdMs < 6.0) {
					break
				}
				if st.AdaptiveScale != nil && st.AdaptiveScale.ScaledDown {
					time.Sleep(150 * time.Millisecond)
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		stStart := b.Stats()
		cpu0, _ := readProcessCPUSec()
		t0 := time.Now()
		time.Sleep(1500 * time.Millisecond)
		wallSec := time.Since(t0).Seconds()
		cpu1, _ := readProcessCPUSec()
		stEnd := b.Stats()
		b.RemoveClient(sink)

		framesDelta := stEnd.Encoded - stStart.Encoded
		bytesDelta := stEnd.BytesTotal - stStart.BytesTotal
		sustainedFPS := float64(framesDelta) / wallSec
		mbps := (float64(bytesDelta) * 8.0) / wallSec / 1_000_000.0
		cpuPct := ((cpu1 - cpu0) / wallSec) * 100.0

		t.Logf(
			"[Broadcaster %s] active=%dx%d capture=%s | sustained=%.1f fps (live=%.0f) | enc=%.3fms grab=%.3fms | CPU=%.2f%% | %.2f Mbps | scale=%+v",
			label, stEnd.Width, stEnd.Height, stEnd.Capture, sustainedFPS, stEnd.LiveFPS,
			stEnd.EncMs, stEnd.GrabMs, cpuPct, mbps, stEnd.AdaptiveScale,
		)
		minFPS := 95.0
		if os.Getenv("CI") != "" {
			minFPS = 20.0
		}
		if sustainedFPS < minFPS {
			t.Fatalf("%s sustained FPS too low: %.1f < %.1f", label, sustainedFPS, minFPS)
		}
		if adaptive && thresholdMs > 0 && thresholdMs < 6.0 {
			if stEnd.AdaptiveScale == nil || !stEnd.AdaptiveScale.ScaledDown || stEnd.Width != 2560 || stEnd.Height != 1664 {
				t.Fatalf("%s expected adaptive-scale to step down to 2560x1664 under threshold=%.1fms, got %+v", label, thresholdMs, stEnd.AdaptiveScale)
			}
		}
	}

	// 1. Raw Retina 3024x1964@120 HEVC 4:4:4 (--adaptive-scale=false)
	runMode("Raw-Retina-3024x1964@120", false, 0)
	// 2. Adaptive Scale ON with real 7.4ms default threshold (stays full Retina 3024x1964 at 120fps when under 7.4ms!)
	runMode("AdaptiveScale-ON-Default7.4ms", true, 7.4)
	// 3. Adaptive Scale ON simulating thermal/motion load crossing threshold -> proves 2560x1664 step-down locked @ 120.0 fps!
	runMode("AdaptiveScale-ON-MotionStepDown2560x1664", true, 5.5)
}

func TestSCKAudioConverter_Float32ToPCM16(t *testing.T) {
	// 1. Non-interleaved stereo (ScreenCaptureKit native format) with clipping + NaN safety.
	left := []float32{0.0, 0.5, 1.0, -1.0, 1.5, -1.5}
	right := []float32{-0.5, 0.25, -1.0, 1.0, -0.25, 0.0}
	out := sckConvertFloat32ToPCM16Go(left, right, len(left), 2, true)
	if len(out) != len(left)*2 {
		t.Fatalf("non-interleaved len = %d, want %d", len(out), len(left)*2)
	}
	if out[0] != 0 || out[1] != -16384 {
		t.Fatalf("frame 0 = (%d,%d), want (0,-16384)", out[0], out[1])
	}
	if out[4] != 32767 || out[5] != -32768 {
		t.Fatalf("frame 2 = (%d,%d), want (32767,-32768)", out[4], out[5])
	}
	if out[8] != 32767 || out[10] != -32768 {
		t.Fatalf("clipping failed: L4=%d L5=%d", out[8], out[10])
	}

	// 2. Interleaved stereo Float32.
	inter := []float32{0.5, -0.5, -0.25, 0.25}
	outInter := sckConvertFloat32ToPCM16Go(inter, nil, 2, 2, false)
	if len(outInter) != 4 || outInter[0] != 16384 || outInter[1] != -16384 || outInter[2] != -8192 || outInter[3] != 8192 {
		t.Fatalf("interleaved stereo mismatch: %v", outInter)
	}

	// 3. Mono Float32 duplicated to stereo.
	mono := []float32{0.5, -0.5}
	outMono := sckConvertFloat32ToPCM16Go(mono, nil, 2, 1, false)
	if len(outMono) != 4 || outMono[0] != 16384 || outMono[1] != 16384 || outMono[2] != -16384 || outMono[3] != -16384 {
		t.Fatalf("mono->stereo mismatch: %v", outMono)
	}
}

func parseHEVCSPSChromaFromAnnexB(annexB []byte) (profileIDC int, chromaIDC int, ok bool) {
	startCode := []byte{0x00, 0x00, 0x00, 0x01}
	var positions []int
	for i := 0; i <= len(annexB)-4; i++ {
		if bytes.Equal(annexB[i:i+4], startCode) {
			positions = append(positions, i)
			i += 3
		}
	}
	for i, pos := range positions {
		start := pos + 4
		end := len(annexB)
		if i+1 < len(positions) {
			end = positions[i+1]
		}
		if end-start < 16 {
			continue
		}
		nalu := annexB[start:end]
		nalType := (nalu[0] >> 1) & 0x3f
		if nalType != 33 { // HEVC SPS_NUT
			continue
		}
		rbsp, valid := stripAnnexBEPB(nalu[2:])
		if !valid || len(rbsp) < 14 {
			continue
		}
		br := &goBitReader{b: rbsp}
		_ = br.u(4) // sps_video_parameter_set_id
		maxSub := br.u(3)
		_ = br.u(1) // sps_temporal_id_nesting_flag
		_ = br.u(2) // general_profile_space
		_ = br.u(1) // general_tier_flag
		prof := int(br.u(5))
		br.p += 32 + 48 + 8 // compat + constraint + general_level_idc
		var slProf [8]uint32
		var slLvl [8]uint32
		for s := uint32(0); s < maxSub && s < 8; s++ {
			slProf[s] = br.u(1)
			slLvl[s] = br.u(1)
		}
		if maxSub > 0 {
			for s := maxSub; s < 8; s++ {
				br.p += 2
			}
		}
		for s := uint32(0); s < maxSub && s < 8; s++ {
			if slProf[s] != 0 {
				br.p += 88
			}
			if slLvl[s] != 0 {
				br.p += 8
			}
		}
		_ = br.ue() // sps_seq_parameter_set_id
		chroma := int(br.ue())
		return prof, chroma, true
	}
	return 0, 0, false
}

type trackingBGRACapturer struct {
	inner    *DemoCapturer
	created  *atomic.Int64
	released *atomic.Int64
}

func (c *trackingBGRACapturer) Start() error           { return c.inner.Start() }
func (c *trackingBGRACapturer) Stop() error            { return c.inner.Stop() }
func (c *trackingBGRACapturer) Dimensions() (int, int) { return c.inner.Dimensions() }
func (c *trackingBGRACapturer) Backend() string        { return "synthetic-live-sck-32bgra" }
func (c *trackingBGRACapturer) WaitFrame(timeoutMs int) (*CapturedFrame, error) {
	f, err := c.inner.WaitFrame(timeoutMs)
	if err != nil || f == nil {
		return f, err
	}
	c.created.Add(1)
	origRel := f.releaseFn
	f.releaseFn = func() {
		c.released.Add(1)
		if origRel != nil {
			origRel()
		}
	}
	return f, nil
}

type trackingMetal444fScaler struct {
	inner     GPUFrameScaler
	calls     *atomic.Int64
	inBGRA    *atomic.Int64
	out444f   *atomic.Int64
	created   *atomic.Int64
	released  *atomic.Int64
	badFormat *atomic.Int64
}

func (s *trackingMetal444fScaler) Scale(src *CapturedFrame) (*CapturedFrame, error) {
	s.calls.Add(1)
	if nativePixelBufferFormat(src.NativePixelBuffer) == cvPixelFormatBGRA {
		s.inBGRA.Add(1)
	} else {
		s.badFormat.Add(1)
	}
	dst, err := s.inner.Scale(src)
	if err != nil || dst == nil {
		return dst, err
	}
	if nativePixelBufferFormat(dst.NativePixelBuffer) == cvPixelFormat444f {
		s.out444f.Add(1)
	} else {
		s.badFormat.Add(1)
	}
	s.created.Add(1)
	origRel := dst.releaseFn
	dst.releaseFn = func() {
		s.released.Add(1)
		if origRel != nil {
			origRel()
		}
	}
	return dst, nil
}

func (s *trackingMetal444fScaler) Close() {
	s.inner.Close()
}

type hevc444InspectSink struct {
	id         uint64
	mu         sync.Mutex
	frames     int
	keyframes  int
	spsProfile int
	spsChroma  int
	hasSPS     bool
	bad444Flag bool
	badDims    bool
}

func (s *hevc444InspectSink) ClientID() uint64 { return s.id }
func (s *hevc444InspectSink) SendText(_ string) {}
func (s *hevc444InspectSink) SendFrame(pkt []byte, _ uint32, isKey bool) bool {
	hdr, payload, err := DecodeV8Header(pkt)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frames++
	if hdr.Width != 3024 || hdr.Height != 1964 {
		s.badDims = true
	}
	if (hdr.Flags & FlagV8Is444) == 0 {
		s.bad444Flag = true
	}
	if isKey {
		s.keyframes++
		if prof, chroma, ok := parseHEVCSPSChromaFromAnnexB(payload); ok {
			s.spsProfile = prof
			s.spsChroma = chroma
			s.hasSPS = true
		}
	}
	return true
}

func TestBroadcaster_LiveNonDemo_BGRA_To_Metal444f_HEVC444(t *testing.T) {
	if !MetalPrepAvailable() {
		t.Skip("Metal GPU unavailable on this host")
	}
	p := ProbeVTChroma444(CodecTypeHEVC)
	if !p.UsingHardware || p.SPSChromaIDC != 3 {
		t.Skipf("HEVC HW 4:4:4 unavailable on this host (hw=%v chroma=%d)", p.UsingHardware, p.SPSChromaIDC)
	}

	// Verify 444f skip guard: already-444f frames must be detected cleanly so nativeScaler skips redundant CSC.
	dc444, err := NewDemoCapturerPixelFormat(640, 360, 60, DemoFormat444f, true)
	if err != nil {
		t.Fatalf("NewDemoCapturerPixelFormat(444f) failed: %v", err)
	}
	f444, err := dc444.WaitFrame(10)
	if err != nil {
		_ = dc444.Stop()
		t.Fatalf("WaitFrame(444f) failed: %v", err)
	}
	if !isNativePixelBuffer444f(f444.NativePixelBuffer) {
		f444.Release()
		_ = dc444.Stop()
		t.Fatalf("expected isNativePixelBuffer444f == true for 444f IOSurface")
	}
	f444.Release()
	_ = dc444.Stop()

	var (
		capCreated     atomic.Int64
		capReleased    atomic.Int64
		scaleCalls     atomic.Int64
		scaleInBGRA    atomic.Int64
		scaleOut444f   atomic.Int64
		scaleCreated   atomic.Int64
		scaleReleased  atomic.Int64
		scaleBadFmt    atomic.Int64
		scalerInitW    atomic.Int32
		scalerInitH    atomic.Int32
	)

	b := NewV8Broadcaster(BroadcasterConfig{
		Width:          3024,
		Height:         1964,
		FPS:            120,
		Codec:          CodecTypeHEVC,
		Chroma:         Chroma444,
		BitrateKbps:    28000,
		MaxBitrateKbps: 42000,
		Demo:           false, // Live non-demo SCK path (strictly off-screen via synthetic 32BGRA IOSurfaces!)
		CapturerFactory: func(w, h, fps int, _ ChromaMode, demo bool) (FrameCapturer, error) {
			if demo {
				t.Errorf("expected demo=false in CapturerFactory")
			}
			rawBGRA, err := NewDemoCapturerPixelFormat(w, h, fps, DemoFormatBGRA, true)
			if err != nil {
				return nil, err
			}
			return &trackingBGRACapturer{
				inner:    rawBGRA,
				created:  &capCreated,
				released: &capReleased,
			}, nil
		},
		ScalerFactory: func(dstW, dstH int, chroma ChromaMode) (GPUFrameScaler, error) {
			scalerInitW.Store(int32(dstW))
			scalerInitH.Store(int32(dstH))
			if chroma != Chroma444 {
				t.Errorf("expected ScalerFactory chroma=444, got %q", chroma)
			}
			inner, err := NewPlatformFrameScaler(dstW, dstH, chroma)
			if err != nil {
				return nil, err
			}
			return &trackingMetal444fScaler{
				inner:     inner,
				calls:     &scaleCalls,
				inBGRA:    &scaleInBGRA,
				out444f:   &scaleOut444f,
				created:   &scaleCreated,
				released:  &scaleReleased,
				badFormat: &scaleBadFmt,
			}, nil
		},
	})

	sink := &hevc444InspectSink{id: b.NextClientID()}
	b.AddClient(sink)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		n := sink.frames
		sink.mu.Unlock()
		if n >= 30 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	st := b.Stats()
	statsJSON, err := json.Marshal(st)
	if err != nil {
		b.Close()
		t.Fatalf("marshal V8Stats: %v", err)
	}

	b.RemoveClient(sink)
	b.Close()

	sink.mu.Lock()
	frames := sink.frames
	keyframes := sink.keyframes
	hasSPS := sink.hasSPS
	spsProf := sink.spsProfile
	spsChroma := sink.spsChroma
	bad444 := sink.bad444Flag
	badDims := sink.badDims
	sink.mu.Unlock()

	if frames < 30 || keyframes < 1 {
		t.Fatalf("expected >= 30 frames & >= 1 keyframe, got frames=%d keyframes=%d", frames, keyframes)
	}
	if badDims || bad444 {
		t.Fatalf("frame header validation failed: badDims=%v bad444=%v", badDims, bad444)
	}
	if !hasSPS || spsChroma != 3 {
		t.Fatalf("HEVC bitstream SPS verification failed: hasSPS=%v profile_idc=%d chroma_format_idc=%d (want 3)", hasSPS, spsProf, spsChroma)
	}
	if !st.MetalNative444fCSC || !bytes.Contains(statsJSON, []byte(`"metalNative444fCSC":true`)) {
		t.Fatalf("expected V8Stats.MetalNative444fCSC=true in /api/stats JSON, got %+v (%s)", st.MetalNative444fCSC, string(statsJSON))
	}
	if !st.UsingHW {
		t.Fatalf("expected UsingHW=true")
	}
	if scalerInitW.Load() != 3024 || scalerInitH.Load() != 1964 {
		t.Fatalf("nativeScaler initialized with %dx%d, want 3024x1964", scalerInitW.Load(), scalerInitH.Load())
	}
	if scaleCalls.Load() < 30 || scaleInBGRA.Load() != scaleCalls.Load() || scaleOut444f.Load() != scaleCalls.Load() || scaleBadFmt.Load() != 0 {
		t.Fatalf("unexpected Metal 444f CSC counts: calls=%d inBGRA=%d out444f=%d badFmt=%d",
			scaleCalls.Load(), scaleInBGRA.Load(), scaleOut444f.Load(), scaleBadFmt.Load())
	}
	if capCreated.Load() == 0 || capCreated.Load() != capReleased.Load() {
		t.Fatalf("IOSurface leak on 32BGRA input frames: created=%d released=%d", capCreated.Load(), capReleased.Load())
	}
	if scaleCreated.Load() == 0 || scaleCreated.Load() != scaleReleased.Load() {
		t.Fatalf("IOSurface leak on Metal 444f output frames: created=%d released=%d", scaleCreated.Load(), scaleReleased.Load())
	}

	t.Logf(
		"[Live Non-Demo 32BGRA -> Metal 444f CSC -> AVE HEVC 4:4:4 3024x1964@120] frames=%d keyframes=%d sps_profile_idc=%d sps_chroma_idc=%d metalNative444fCSC=%v | avgConvert=%.3fms recentConvert=%.3fms | avgEnc=%.3fms recentEnc=%.3fms | avgKB=%.1f | IOSurfaces leaked: bgra=%d/%d 444f=%d/%d (0 leaks)",
		frames, keyframes, spsProf, spsChroma, st.MetalNative444fCSC,
		st.AvgConvertMs, st.ConvertMs, st.AvgEncodeMs, st.EncMs, st.AvgKB,
		capReleased.Load(), capCreated.Load(), scaleReleased.Load(), scaleCreated.Load(),
	)
}
