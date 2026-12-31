package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"pulse-linux-gpu/gpu"
)

func makeTestLinuxCaps(nvencOK, vaapiOK, vaapiIntel444, pwOK, x11OK bool) gpu.GPUCapabilities {
	caps := gpu.GPUCapabilities{
		Version:     gpu.PulseLinuxVersion,
		OS:          "linux",
		Arch:        "amd64",
		GoVersion:   runtime.Version(),
		SessionType: "wayland",
		CaptureBackends: []gpu.CaptureBackendInfo{
			{Name: "pipewire-dmabuf", Available: pwOK, ZeroCopy: true, Detail: "pipewire test"},
			{Name: "x11-shm", Available: x11OK, ZeroCopy: false, Detail: "x11 test"},
		},
		EncoderBackends: []gpu.EncoderBackendInfo{
			{
				Name:            "nvenc",
				Available:       nvencOK,
				Hardware:        true,
				ZeroCopyDMABuf:  nvencOK,
				SupportsH264:    nvencOK,
				SupportsH264444: nvencOK,
				SupportsHEVC:    nvencOK,
				SupportsHEVC444: nvencOK,
				DevicePath:      "/dev/nvidia0",
				Detail:          "nvenc test",
			},
			{
				Name:            "vaapi",
				Available:       vaapiOK,
				Hardware:        true,
				ZeroCopyDMABuf:  vaapiOK,
				SupportsH264:    vaapiOK,
				SupportsH264444: false,
				SupportsHEVC:    vaapiOK,
				SupportsHEVC444: vaapiOK && vaapiIntel444,
				DevicePath:      "/dev/dri/renderD128",
				Detail:          "vaapi test",
			},
			{
				Name:            "libx264-444",
				Available:       true,
				Hardware:        false,
				ZeroCopyDMABuf:  false,
				SupportsH264:    true,
				SupportsH264444: true,
				Detail:          "software CPU fallback",
			},
		},
	}
	gpu.SelectBestPipeline(&caps)
	return caps
}

func TestSelectLinuxBackendFallbackAndPriority(t *testing.T) {
	// 1. auto with NVENC + VAAPI + PipeWire -> prefers nvenc + pipewire zero-copy HEVC 4:4:4.
	bothCaps := makeTestLinuxCaps(true, true, true, true, true)
	sel := selectLinuxBackendFromCaps(bothCaps, "auto", "auto")
	if sel.Encoder != "nvenc" || sel.Capture != "pipewire" || !sel.Hardware || !sel.ZeroCopy || sel.Fallback {
		t.Fatalf("auto NVENC+PipeWire mismatch: %+v", sel)
	}
	if sel.Codec != gpu.CodecTypeHEVC || sel.Chroma != gpu.Chroma444 {
		t.Fatalf("auto NVENC expected HEVC 4:4:4, got %s %s", sel.Codec, sel.Chroma)
	}

	// 2. auto with Intel VAAPI (no NVENC) + PipeWire -> selects vaapi + pipewire zero-copy HEVC 4:4:4.
	intelCaps := makeTestLinuxCaps(false, true, true, true, true)
	sel = selectLinuxBackendFromCaps(intelCaps, "auto", "auto")
	if sel.Encoder != "vaapi" || sel.Capture != "pipewire" || !sel.Hardware || !sel.ZeroCopy || sel.Fallback {
		t.Fatalf("auto Intel VAAPI mismatch: %+v", sel)
	}
	if sel.DRMRenderNode != "/dev/dri/renderD128" || sel.Codec != gpu.CodecTypeHEVC || sel.Chroma != gpu.Chroma444 {
		t.Fatalf("auto Intel VAAPI expected renderD128 HEVC 4:4:4, got %+v", sel)
	}

	// 3. auto with AMD VAAPI (4:2:0) + PipeWire -> selects vaapi + pipewire zero-copy HEVC 4:2:0.
	amdCaps := makeTestLinuxCaps(false, true, false, true, true)
	sel = selectLinuxBackendFromCaps(amdCaps, "auto", "auto")
	if sel.Encoder != "vaapi" || sel.Capture != "pipewire" || !sel.ZeroCopy || sel.Codec != gpu.CodecTypeHEVC || sel.Chroma != gpu.Chroma420 {
		t.Fatalf("auto AMD VAAPI mismatch: %+v", sel)
	}

	// 4. Explicit vaapi when NVENC is also present -> honors vaapi.
	sel = selectLinuxBackendFromCaps(bothCaps, "vaapi", "pipewire")
	if sel.Encoder != "vaapi" || sel.Capture != "pipewire" || !sel.Hardware || sel.Fallback {
		t.Fatalf("explicit vaapi mismatch: %+v", sel)
	}

	// 5. Explicit x264 even when NVENC + VAAPI exist -> honors software libx264 High 4:4:4 without fallback flag.
	sel = selectLinuxBackendFromCaps(bothCaps, "x264", "x11")
	if sel.Encoder != "x264" || sel.Capture != "x11" || sel.Hardware || sel.ZeroCopy || sel.Fallback {
		t.Fatalf("explicit x264+x11 mismatch: %+v", sel)
	}
	if sel.Codec != gpu.CodecTypeH264 || sel.Chroma != gpu.Chroma444 || sel.EncoderBackendName() != "libx264-444" {
		t.Fatalf("explicit x264 codec/chroma mismatch: %+v", sel)
	}

	// 6. Explicit x11 with NVENC -> hardware NVENC active over X11 (ZeroCopy=false).
	sel = selectLinuxBackendFromCaps(bothCaps, "nvenc", "x11")
	if sel.Encoder != "nvenc" || sel.Capture != "x11" || !sel.Hardware || sel.ZeroCopy || sel.Fallback {
		t.Fatalf("explicit nvenc+x11 mismatch: %+v", sel)
	}

	// 7. Explicit nvenc when unavailable -> cleanly falls back to x264 High 4:4:4.
	cpuOnlyCaps := makeTestLinuxCaps(false, false, false, false, true)
	sel = selectLinuxBackendFromCaps(cpuOnlyCaps, "nvenc", "auto")
	if sel.Encoder != "x264" || sel.Capture != "x11" || sel.Hardware || !sel.Fallback || !strings.Contains(sel.FallbackReason, "nvenc") {
		t.Fatalf("nvenc unavailable fallback mismatch: %+v", sel)
	}
	if sel.Codec != gpu.CodecTypeH264 || sel.Chroma != gpu.Chroma444 {
		t.Fatalf("nvenc fallback expected H.264 4:4:4, got %s %s", sel.Codec, sel.Chroma)
	}

	// 8. Explicit vaapi + pipewire when both unavailable -> cleanly falls back to x264 + x11.
	sel = selectLinuxBackendFromCaps(cpuOnlyCaps, "vaapi", "pipewire")
	if sel.Encoder != "x264" || sel.Capture != "x11" || sel.Hardware || !sel.Fallback {
		t.Fatalf("vaapi+pipewire fallback mismatch: %+v", sel)
	}
	if !strings.Contains(sel.FallbackReason, "vaapi") || !strings.Contains(sel.FallbackReason, "pipewire") {
		t.Fatalf("expected both vaapi and pipewire in fallback reason, got %q", sel.FallbackReason)
	}

	// 9. auto on CPU-only Linux VM -> falls back cleanly to x264 High 4:4:4.
	sel = selectLinuxBackendFromCaps(cpuOnlyCaps, "auto", "auto")
	if sel.Encoder != "x264" || sel.Capture != "x11" || sel.Hardware || !sel.Fallback {
		t.Fatalf("CPU-only auto fallback mismatch: %+v", sel)
	}

	// 10. Live SelectLinuxBackend call on current host (macOS or Linux).
	liveAuto := SelectLinuxBackend("auto", "auto")
	liveX264 := SelectLinuxBackend("x264", "x11")
	if liveX264.Encoder != "x264" || liveX264.Capture != "x11" || liveX264.Hardware || liveX264.Fallback {
		t.Fatalf("live SelectLinuxBackend(x264, x11) mismatch: %+v", liveX264)
	}
	if runtime.GOOS != "linux" {
		if liveAuto.Encoder != "x264" || liveAuto.Capture != "x11" || liveAuto.Hardware || !liveAuto.Fallback {
			t.Fatalf("non-Linux SelectLinuxBackend(auto, auto) should fallback to x264+x11, got %+v", liveAuto)
		}
		liveNV := SelectLinuxBackend("nvenc", "pipewire")
		if liveNV.Encoder != "x264" || liveNV.Capture != "x11" || !liveNV.Fallback {
			t.Fatalf("non-Linux SelectLinuxBackend(nvenc, pipewire) should fallback, got %+v", liveNV)
		}
	}
}

func TestDoctorIncludesLinuxGPUCheckAndServeFlags(t *testing.T) {
	// Verify live `pulse doctor` includes linux-gpu row and exits 0.
	var out, errBuf bytes.Buffer
	if rc := dispatchCLI([]string{"doctor"}, &out, &errBuf); rc != 0 {
		t.Fatalf("doctor exit=%d stderr=%q", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "linux-gpu") {
		t.Fatalf("doctor table missing linux-gpu row:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if rc := dispatchCLI([]string{"doctor", "--json"}, &out, &errBuf); rc != 0 {
		t.Fatalf("doctor --json exit=%d stderr=%q", rc, errBuf.String())
	}
	var checks []DoctorCheck
	if err := json.Unmarshal(out.Bytes(), &checks); err != nil {
		t.Fatalf("invalid doctor json: %v", err)
	}
	found := false
	for _, c := range checks {
		if c.Name == "linux-gpu" {
			found = true
			for _, token := range []string{"nvenc=", "vaapi=", "pipewire=", "x11=", "x264="} {
				if !strings.Contains(c.Detail, token) {
					t.Fatalf("linux-gpu detail missing %q: %q", token, c.Detail)
				}
			}
		}
	}
	if !found {
		t.Fatalf("doctor --json missing linux-gpu check: %+v", checks)
	}

	// Verify Linux GPU doctor formatting for NVENC zero-copy and CPU fallback cases.
	nvCheck := formatLinuxGPUDoctorCheck(makeTestLinuxCaps(true, false, false, true, true))
	if nvCheck.Status != "ok" || !strings.Contains(nvCheck.Detail, "nvenc=ok(444)") || !strings.Contains(nvCheck.Detail, "zero-copy") {
		t.Fatalf("unexpected NVENC doctor check: %+v", nvCheck)
	}
	vaCheck := formatLinuxGPUDoctorCheck(makeTestLinuxCaps(false, true, true, true, false))
	if vaCheck.Status != "ok" || !strings.Contains(vaCheck.Detail, "vaapi=ok(/dev/dri/renderD128)") {
		t.Fatalf("unexpected VAAPI doctor check: %+v", vaCheck)
	}
	cpuCheck := formatLinuxGPUDoctorCheck(makeTestLinuxCaps(false, false, false, false, true))
	if cpuCheck.Status != "warn" || !strings.Contains(cpuCheck.Detail, "software fallback") {
		t.Fatalf("unexpected CPU-only Linux doctor check: %+v", cpuCheck)
	}

	// Verify `pulse serve --help` exposes -encoder and -capture flags.
	out.Reset()
	errBuf.Reset()
	if rc := dispatchCLI([]string{"serve", "--help"}, &out, &errBuf); rc != 0 {
		t.Fatalf("serve --help exit=%d", rc)
	}
	help := errBuf.String()
	for _, flagName := range []string{"-encoder", "-capture"} {
		if !strings.Contains(help, flagName) {
			t.Fatalf("serve --help missing %q:\n%s", flagName, help)
		}
	}
}

func TestRunGPUBackendLoop_EndToEndWebSocketH264AndHEVC444(t *testing.T) {
	cases := []struct {
		name           string
		codec          gpu.FrameCodec
		encoderBackend string
		wantCodec      string
		wantProfile    string
		wantHEVCFlag   bool
	}{
		{
			name:           "H264_High444_NVENC",
			codec:          gpu.CodecTypeH264,
			encoderBackend: "linux-nvenc-v12-synthetic",
			wantCodec:      "avc1.F4002A",
			wantProfile:    gpu.ProfileH264High444HW,
			wantHEVCFlag:   false,
		},
		{
			name:           "HEVC_Main444_NVENC",
			codec:          gpu.CodecTypeHEVC,
			encoderBackend: "linux-nvenc-hevc444-synthetic",
			wantCodec:      "hvc1.4.10.L123.90",
			wantProfile:    gpu.ProfileHEVC444HW,
			wantHEVCFlag:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseGoroutines := runtime.NumGoroutine()

			capSrc := gpu.NewSyntheticDMABufCapturer(1920, 1080, 60, gpu.DRMFormatXRGB8888, gpu.DRMFormatModLinear)
			enc, err := gpu.NewSyntheticAnnexBEncoder(gpu.EncoderConfig{
				Width:          1920,
				Height:         1080,
				FPS:            60,
				Codec:          tc.codec,
				Chroma:         gpu.Chroma444,
				BitrateKbps:    10000,
				MaxBitrateKbps: 12000,
				BaseCRF:        18.0,
				LowLatency:     true,
				ZeroCopyDMABuf: true,
			}, tc.encoderBackend)
			if err != nil {
				t.Fatalf("NewSyntheticAnnexBEncoder: %v", err)
			}

			b := NewV8BroadcasterWithGPUBackend(
				":99",
				DefaultPreset,
				1920,
				1080,
				60,
				DefaultBaseCRF,
				DefaultMaxKbps,
				capSrc,
				enc,
			)
			b.SetIntraRefresh(true)

			// Seed a 0x09 cursor frame to verify cursor plane works identically alongside GPU loop.
			cursorRGBA := makeCursorRGBA(16, 16, 33)
			cursorPkt, err := EncodeCursorFrame(CursorFrame{HotX: 3, HotY: 4, W: 16, H: 16, RGBA: cursorRGBA})
			if err != nil {
				b.Close()
				_ = enc.Close()
				t.Fatalf("EncodeCursorFrame: %v", err)
			}
			wantCursorHash := HashCursorRGBA(cursorRGBA)
			b.BroadcastCursor(cursorPkt)

			mux := newHTTPMux(b, nil, nil, nil, ":99", "/bin/true")
			srv := httptest.NewServer(mux)

			wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
			conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if err != nil {
				srv.Close()
				b.Close()
				_ = enc.Close()
				t.Fatalf("ws dial: %v", err)
			}

			// 1. Verify HelloMessage advertises exact GPU codec string & profile.
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			mtHello, rawHello, err := conn.ReadMessage()
			if err != nil || mtHello != websocket.TextMessage {
				t.Fatalf("expected hello text frame, got mt=%d err=%v", mtHello, err)
			}
			var hello HelloMessage
			if err := json.Unmarshal(rawHello, &hello); err != nil {
				t.Fatalf("unmarshal hello: %v (%q)", err, string(rawHello))
			}
			if hello.Type != "hello" || hello.Codec != tc.wantCodec || hello.Profile != tc.wantProfile ||
				hello.W != 1920 || hello.H != 1080 || hello.FPS != 60 {
				t.Fatalf("unexpected hello: %+v (want codec=%q profile=%q)", hello, tc.wantCodec, tc.wantProfile)
			}

			// Send a sequenced wheel event to verify scrollAck reconciliation through runGPUBackendLoop.
			if err := conn.WriteJSON(map[string]any{
				"t":         "wp",
				"x":         0.5,
				"y":         0.5,
				"dx":        0,
				"dy":        64,
				"scrollSeq": 9,
			}); err != nil {
				t.Fatalf("write wp: %v", err)
			}

			var (
				gotCursor    bool
				gotScrollAck bool
				videoFrames  int
				firstEpoch   uint32
				lastFrameID  uint32
			)

			deadline := time.Now().Add(4 * time.Second)
			for (videoFrames < 5 || !gotCursor || !gotScrollAck) && time.Now().Before(deadline) {
				_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				mt, msg, readErr := conn.ReadMessage()
				if readErr != nil {
					t.Fatalf("ws read error after %d frames (cursor=%v scrollAck=%v): %v", videoFrames, gotCursor, gotScrollAck, readErr)
				}
				if mt == websocket.TextMessage {
					var ack ScrollAckMessage
					if json.Unmarshal(msg, &ack) == nil && ack.Type == "scrollAck" {
						if ack.ScrollSeq != 9 || ack.ActualDy != 64 {
							t.Fatalf("unexpected scrollAck: %+v", ack)
						}
						gotScrollAck = true
					}
					continue
				}
				if len(msg) == 0 {
					continue
				}
				switch msg[0] {
				case WireMagicCursor:
					decCur, decErr := DecodeCursorFrame(msg)
					if decErr != nil || decCur.Hash != wantCursorHash {
						t.Fatalf("cursor frame decode mismatch: %+v err=%v", decCur, decErr)
					}
					gotCursor = true

				case WireMagicV8:
					hdr, payload, decErr := DecodeV8Header(msg)
					if decErr != nil {
						t.Fatalf("DecodeV8Header: %v", decErr)
					}
					if hdr.Width != 1920 || hdr.Height != 1080 {
						t.Fatalf("unexpected 0x06 dims: %dx%d", hdr.Width, hdr.Height)
					}
					if (hdr.Flags & FlagV8Is444) == 0 {
						t.Fatalf("expected FlagV8Is444 set on GPU 4:4:4 frame %d, flags=0x%02x", videoFrames, hdr.Flags)
					}
					gotHEVC := (hdr.Flags & FlagV8IsHEVC) != 0
					if gotHEVC != tc.wantHEVCFlag {
						t.Fatalf("frame %d FlagV8IsHEVC=%v, want %v (flags=0x%02x)", videoFrames, gotHEVC, tc.wantHEVCFlag, hdr.Flags)
					}

					if videoFrames == 0 {
						if (hdr.Flags & FlagV8IsKey) == 0 {
							t.Fatalf("first GPU 0x06 frame must be keyframe, flags=0x%02x", hdr.Flags)
						}
						firstEpoch = hdr.Epoch
						ps := gpu.ExtractAnnexBParamSets(payload, tc.codec)
						if !ps.HasIDR || len(ps.SPS) == 0 || len(ps.PPS) == 0 || ps.ChromaFormatIDC != 3 {
							t.Fatalf("invalid keyframe Annex-B 4:4:4 param sets: %+v", ps)
						}
						if tc.codec == gpu.CodecTypeHEVC && (len(ps.VPS) == 0 || ps.HEVCProfileIDC != 4) {
							t.Fatalf("invalid HEVC 4:4:4 RExt VPS/profile: %+v", ps)
						}
						if tc.codec == gpu.CodecTypeH264 && ps.H264ProfileIDC != gpu.H264Profile444 {
							t.Fatalf("invalid H.264 4:4:4 profile_idc: %+v", ps)
						}
					} else {
						if hdr.Epoch != firstEpoch || hdr.FrameID <= lastFrameID {
							t.Fatalf("non-monotonic frame ordering: epoch=%d (want %d) fid=%d (prev %d)", hdr.Epoch, firstEpoch, hdr.FrameID, lastFrameID)
						}
					}
					lastFrameID = hdr.FrameID
					videoFrames++

					// Send ACK back to exercise FlowController integration.
					_ = conn.WriteJSON(map[string]any{"t": "ack", "ep": hdr.Epoch, "fid": hdr.FrameID})
				}
			}

			if videoFrames < 5 {
				t.Fatalf("expected >= 5 live 0x06 frames from runGPUBackendLoop, got %d", videoFrames)
			}
			if !gotCursor {
				t.Fatalf("expected 0x09 cursor frame alongside GPU 0x06 stream")
			}
			if !gotScrollAck {
				t.Fatalf("expected scrollAck message alongside GPU 0x06 stream")
			}

			// 2. Verify /api/stats reports encoderBackend, captureBackend, codec, profile, and live counters.
			resp, err := http.Get(srv.URL + "/api/stats")
			if err != nil {
				t.Fatalf("GET /api/stats: %v", err)
			}
			var statsMap map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&statsMap); err != nil {
				resp.Body.Close()
				t.Fatalf("decode /api/stats: %v", err)
			}
			resp.Body.Close()

			if statsMap["encoderBackend"] != tc.encoderBackend {
				t.Fatalf("/api/stats encoderBackend = %v, want %q", statsMap["encoderBackend"], tc.encoderBackend)
			}
			if statsMap["captureBackend"] != capSrc.Backend() {
				t.Fatalf("/api/stats captureBackend = %v, want %q", statsMap["captureBackend"], capSrc.Backend())
			}
			if statsMap["codec"] != tc.wantCodec {
				t.Fatalf("/api/stats codec = %v, want %q", statsMap["codec"], tc.wantCodec)
			}
			if statsMap["profile"] != tc.wantProfile {
				t.Fatalf("/api/stats profile = %v, want %q", statsMap["profile"], tc.wantProfile)
			}
			if encoded, ok := statsMap["encoded"].(float64); !ok || encoded < 5 {
				t.Fatalf("/api/stats encoded = %v, want >= 5", statsMap["encoded"])
			}
			if uint32(statsMap["cursorHash"].(float64)) != wantCursorHash {
				t.Fatalf("/api/stats cursorHash = %v, want %d", statsMap["cursorHash"], wantCursorHash)
			}
			if uint64(statsMap["scrollAckSeq"].(float64)) != 9 {
				t.Fatalf("/api/stats scrollAckSeq = %v, want 9", statsMap["scrollAckSeq"])
			}

			// 3. Clean shutdown and strict zero-leak verification (DMA-BUF frames + goroutines).
			_ = conn.Close()
			srv.Close()
			b.Close()
			if err := enc.Close(); err != nil {
				t.Fatalf("enc.Close: %v", err)
			}

			emitted := capSrc.EmittedCount()
			released := capSrc.ReleasedCount()
			if emitted == 0 {
				t.Fatalf("expected emitted DMA-BUF frames > 0")
			}
			if emitted != released {
				t.Fatalf("DMA-BUF leak detected after shutdown: emitted=%d released=%d", emitted, released)
			}
			if enc.ZeroCopyHits() != emitted {
				t.Fatalf("zero-copy hits = %d, want %d", enc.ZeroCopyHits(), emitted)
			}

			// Allow httptest/WS reader goroutines a brief moment to unwind, then verify no goroutine leak.
			gDeadline := time.Now().Add(1 * time.Second)
			for runtime.NumGoroutine() > baseGoroutines+2 && time.Now().Before(gDeadline) {
				runtime.Gosched()
				time.Sleep(10 * time.Millisecond)
			}
			if leaked := runtime.NumGoroutine() - baseGoroutines; leaked > 2 {
				t.Fatalf("goroutine leak after clean shutdown: before=%d after=%d (delta=+%d)", baseGoroutines, runtime.NumGoroutine(), leaked)
			}
		})
	}
}
