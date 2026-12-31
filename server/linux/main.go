package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"

	"pulse-v8-daemon/webui"
)

func parseGeometry(geom string) (int, int) {
	parts := strings.Split(geom, "x")
	if len(parts) != 2 {
		return 1920, 1080
	}
	w, errW := strconv.Atoi(parts[0])
	h, errH := strconv.Atoi(parts[1])
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 1920, 1080
	}
	return w, h
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBoolOr(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func handleStatsJSON(broadcaster *V8Broadcaster) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(broadcaster.Stats())
	}
}

func handleClipboardHTTP(broadcaster *V8Broadcaster) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet:
			text, err := broadcaster.ClipboardText()
			if err != nil {
				http.Error(w, `{"error":"clipboard_read_failed"}`, http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"text": text})
		case http.MethodPost, http.MethodPut:
			body, err := io.ReadAll(io.LimitReader(r.Body, maxClipboardBytes+4096))
			if err != nil {
				http.Error(w, `{"error":"invalid_body"}`, http.StatusBadRequest)
				return
			}
			var payload struct {
				Text string `json:"text"`
				Clip string `json:"clip"`
			}
			text := ""
			if json.Unmarshal(body, &payload) == nil && (payload.Text != "" || payload.Clip != "") {
				text = payload.Text
				if text == "" {
					text = payload.Clip
				}
			} else {
				text = string(body)
			}
			if err := broadcaster.SetClipboard(text); err != nil {
				http.Error(w, `{"error":"clipboard_write_failed"}`, http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "bytes": len(text)})
		default:
			w.Header().Set("Allow", "GET, POST, PUT")
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
		}
	}
}

func newHTTPMux(
	broadcaster *V8Broadcaster,
	injector *XInputInjector,
	watcher *XWatcher,
	semanticBridge *SemanticBridge,
	display string,
	workloadScript string,
	wtServer ...*WebTransportV8Server,
) *http.ServeMux {
	var benchMu sync.Mutex
	benchRunning := false

	mux := http.NewServeMux()
	mux.Handle("/", webui.Handler())
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}` + "\n"))
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	statsHandler := handleStatsJSON(broadcaster)
	mux.HandleFunc("/stats", statsHandler)
	mux.HandleFunc("/api/stats", statsHandler)
	mux.HandleFunc("/wait", broadcaster.WaitTracker().HandleWait)
	mux.HandleFunc("/clipboard", handleClipboardHTTP(broadcaster))
	if len(wtServer) > 0 && wtServer[0] != nil {
		mux.HandleFunc("/wt-cert-hash", wtServer[0].HandleCertHash)
		mux.HandleFunc("/wt-info", wtServer[0].HandleCertHash)
		mux.HandleFunc("/wt-punch", wtServer[0].HandlePunch)
	} else {
		wtDisabledHandler := func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Set("Cache-Control", "no-store")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":false,"disabled":true}` + "\n"))
		}
		mux.HandleFunc("/wt-cert-hash", wtDisabledHandler)
		mux.HandleFunc("/wt-info", wtDisabledHandler)
	}
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		handleWSV8(w, r, broadcaster, injector, watcher, semanticBridge)
	})
	mux.HandleFunc("/bench", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPost || r.URL.Query().Get("action") == "start" {
			benchMu.Lock()
			if benchRunning {
				benchMu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"started": false,
					"running": true,
					"reason":  "already_running",
				})
				return
			}
			benchRunning = true
			benchMu.Unlock()

			go func() {
				defer func() {
					benchMu.Lock()
					benchRunning = false
					benchMu.Unlock()
				}()
				cmd := exec.Command(workloadScript)
				cmd.Env = append(os.Environ(), "DISPLAY="+display)
				cmd.Stdout = os.Stdout
				cmd.Stderr = os.Stderr
				if err := cmd.Run(); err != nil {
					log.Printf("v8-h264: workload script error: %v", err)
				}
			}()
			_ = json.NewEncoder(w).Encode(map[string]any{"started": true, "running": true})
			return
		}

		benchMu.Lock()
		running := benchRunning
		benchMu.Unlock()
		raw, err := os.ReadFile("/tmp/ab-bench-phase.json")
		if err == nil && len(raw) > 0 {
			var parsed map[string]any
			if json.Unmarshal(raw, &parsed) == nil {
				parsed["running"] = running
				_ = json.NewEncoder(w).Encode(parsed)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"running": running,
			"phase":   "idle",
			"step":    0,
			"total":   4,
		})
	})
	return mux
}

func printCLIUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: pulse <command> [flags]")
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Commands:")
	_, _ = fmt.Fprintln(w, "  serve [flags]    Start the Pulse v8 H.264 4:4:4 + WebTransport server (default)")
	_, _ = fmt.Fprintln(w, "  doctor [flags]   Check platform, X11 extensions, Linux GPU (NVENC/VAAPI/PipeWire), libx264, FEC WASM, and UDP/QUIC")
	_, _ = fmt.Fprintln(w, "  version          Print build and codec version")
}

func runServeCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	listenAddr := fs.String("listen", "0.0.0.0:18774", "HTTP/WebSocket listen address")
	portFlag := fs.Int("port", 0, "HTTP/WebSocket port shorthand (sets --listen 0.0.0.0:<port>)")
	wtListenAddr := fs.String("wt-listen", envOr("PULSE_WT_LISTEN", WebTransportDefaultListenAddr), "HTTP/3 WebTransport QUIC UDP listen address (empty to disable)")
	wtPortFlag := fs.Int("wt-port", 0, "HTTP/3 WebTransport QUIC UDP port shorthand (-1 to disable)")
	display := fs.String("display", envOr("DISPLAY", ":99"), "X11 display")
	geometry := fs.String("geometry", envOr("PULSE_GEOMETRY", "1920x1080"), "capture geometry")
	frameRate := fs.Int("fps", 60, "target capture frame rate")
	encoderFlag := fs.String("encoder", envOr("PULSE_ENCODER", "auto"), "video encoder backend (auto, nvenc, vaapi, x264)")
	captureFlag := fs.String("capture", envOr("PULSE_CAPTURE", "auto"), "screen capture backend (auto, pipewire, x11)")
	chromaFlag := fs.String("chroma", envOr("PULSE_CHROMA", "auto"), "chroma subsampling mode (auto, 444, 420)")
	preset := fs.String("preset", DefaultPreset, "libx264 preset (pulse-fast, ultrafast, superfast, veryfast)")
	baseCRF := fs.Float64("crf", float64(DefaultBaseCRF), "base CRF for partial UI/text frames")
	maxKbps := fs.Int("max-kbps", DefaultMaxKbps, "VBV max bitrate in kbps")
	intraRefresh := fs.Bool("intra-refresh", envBoolOr("PULSE_INTRA_REFRESH", false), "force rolling H.264 intra-refresh even on TCP /ws (auto-enabled on UDP QUIC sessions)")
	adaptiveFEC := fs.Bool("adaptive-fec", envBoolOr("PULSE_ADAPTIVE_FEC", true), "enable adaptive burst Cauchy FEC on QUIC datagrams")
	hideRemoteCursor := fs.Bool("hide-remote-cursor", envBoolOr("PULSE_HIDE_REMOTE_CURSOR", true), "hide remote X11 cursor via XFixesHideCursor when using 0x09 cursor plane")
	audioEnabled := fs.Bool("audio", envBoolOr("PULSE_AUDIO", true), "enable live Linux PipeWire/PulseAudio desktop audio capture (0x04)")
	demoAudio := fs.Bool("demo-audio", envBoolOr("PULSE_DEMO_AUDIO", false), "stream synthetic 440 Hz 48 kHz stereo PCM audio (0x04) for headless testing")
	tokenFlag := fs.String("token", envOr("PULSE_TOKEN", ""), "auth secret token (auto-generated if empty unless --no-auth)")
	noAuth := fs.Bool("no-auth", envBoolOr("PULSE_NO_AUTH", false), "disable token authentication")
	workloadScript := fs.String("workload", "/usr/local/bin/run-workload.sh", "scripted X11 benchmark workload")

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	if *portFlag > 0 {
		*listenAddr = fmt.Sprintf("0.0.0.0:%d", *portFlag)
	}
	if *wtPortFlag < 0 {
		*wtListenAddr = ""
	} else if *wtPortFlag > 0 {
		*wtListenAddr = fmt.Sprintf("0.0.0.0:%d", *wtPortFlag)
	}

	if hideRemoteCursorFlag != nil {
		*hideRemoteCursorFlag = *hideRemoteCursor
	}

	var auth *TokenAuth
	if !*noAuth {
		tok := strings.TrimSpace(*tokenFlag)
		if tok == "" {
			var genErr error
			tok, genErr = GenerateAuthToken()
			if genErr != nil {
				_, _ = fmt.Fprintf(stderr, "v8-h264: auth token generation failed: %v\n", genErr)
				return 1
			}
		}
		auth = NewTokenAuth(tok)
	}

	width, height := parseGeometry(*geometry)
	backendSel := SelectLinuxBackend(*encoderFlag, *captureFlag)
	if backendSel.Fallback && backendSel.FallbackReason != "" {
		log.Printf("v8-gpu: %s (%s)", backendSel.FallbackReason, backendSel.String())
	} else {
		log.Printf("v8-gpu: selected %s", backendSel.String())
	}

	var broadcaster *V8Broadcaster
	if backendSel.Hardware {
		gpuCap, gpuEnc, gpuErr := openLinuxGPUBackend(backendSel, *display, width, height, *frameRate, float32(*baseCRF), *maxKbps)
		if gpuErr != nil {
			log.Printf("v8-gpu: hardware backend init fell back to libx264 High 4:4:4 (%s): %v", *preset, gpuErr)
		} else if gpuCap != nil && gpuEnc != nil {
			defer func() { _ = gpuEnc.Close() }()
			broadcaster = NewV8BroadcasterWithGPUBackend(
				*display,
				*preset,
				width,
				height,
				*frameRate,
				float32(*baseCRF),
				*maxKbps,
				gpuCap,
				gpuEnc,
			)
		}
	}
	if broadcaster == nil {
		broadcaster = NewV8Broadcaster(
			*display,
			*preset,
			width,
			height,
			*frameRate,
			float32(*baseCRF),
			*maxKbps,
		)
		broadcaster.SetBackendInfo("v8-h264-high444", CodecHigh444, ProfileHigh444, "libx264-444", "x11-shm")
	}
	defer broadcaster.Close()
	broadcaster.SetChromaMode(*chromaFlag)
	broadcaster.SetIntraRefresh(*intraRefresh)

	cursorPlane := NewCursorPlane(*display, *hideRemoteCursor)
	defer func() { _ = cursorPlane.Close() }()
	broadcaster.SetCursorPlane(cursorPlane)

	injector, err := NewXInputInjector(*display, width, height)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "v8-h264: X11 input init failed: %v\n", err)
		return 1
	}
	defer injector.Close()
	injector.ReleaseAll()

	watcher, err := NewXWatcher(*display, broadcaster.NotifyActivity)
	if err != nil {
		log.Printf("v8-h264: xwatch warning: %v", err)
	} else {
		defer watcher.Close()
	}

	semanticBridge := NewDefaultSemanticBridge(width, height)
	defer semanticBridge.Close()
	injector.SetSmoothWheelHook(semanticBridge.SmoothWheelHook())

	audioBroadcaster := NewLiveAudioBroadcaster(AudioCaptureOptions{
		Enabled:    *audioEnabled,
		DemoAudio:  *demoAudio,
		SampleRate: AudioDefaultSampleRate,
		Channels:   AudioDefaultChannels,
		FrameMs:    AudioDefaultFrameMs,
	}, broadcaster.MonotonicPtsUs)
	if audioBroadcaster != nil {
		broadcaster.SetAudioBroadcaster(audioBroadcaster)
		audioBroadcaster.Start()
		defer audioBroadcaster.Close()
	}

	adaptiveFECVal := *adaptiveFEC
	var wtServer *WebTransportV8Server
	if strings.TrimSpace(*wtListenAddr) != "" {
		srv, wtErr := NewWebTransportV8Server(WebTransportV8Config{
			ListenAddr:     *wtListenAddr,
			AdaptiveFEC:    &adaptiveFECVal,
			Auth:           auth,
			Host:           broadcaster,
			Injector:       injector,
			Watcher:        watcher,
			SemanticBridge: semanticBridge,
			Audio:          audioBroadcaster,
			OnClipboard: func(_ uint64, text string, _ []byte) {
				_ = broadcaster.SetClipboard(text)
			},
			OnResize: func(_ uint64, rw, rh int, _ float64) {
				nw, nh := broadcaster.RequestResize(rw, rh)
				if nw > 0 && nh > 0 {
					injector.SetSize(nw, nh)
				}
			},
			OnSessionCountChange: func(count int) {
				if !*intraRefresh {
					broadcaster.SetIntraRefresh(count > 0)
				}
			},
		})
		if wtErr != nil {
			log.Printf("v8-h264: WebTransport init warning: %v", wtErr)
		} else if startErr := srv.Start(); startErr != nil {
			log.Printf("v8-h264: WebTransport start warning: %v", startErr)
		} else {
			wtServer = srv
			defer func() { _ = wtServer.Close() }()
			broadcaster.SetFECStatsProvider(wtServer.FECSummary)
			log.Printf("v8-h264: HTTP/3 WebTransport QUIC UDP listening on port %d (adaptive_fec=%v cert_sha256=%s)", wtServer.Port(), adaptiveFECVal, wtServer.CertHashSHA256Base64())
		}
	}

	mux := newHTTPMux(broadcaster, injector, watcher, semanticBridge, *display, *workloadScript, wtServer)
	var handler http.Handler = mux
	if auth != nil && auth.Enabled() {
		handler = auth.Wrap(mux)
	}

	if auth != nil && auth.Enabled() {
		_, _ = fmt.Fprintf(stdout, "Pulse v8 ready: %s\n", FormatAccessURL(*listenAddr, auth.Token()))
	} else {
		_, _ = fmt.Fprintf(stdout, "Pulse v8 ready (auth disabled): %s\n", FormatAccessURL(*listenAddr, ""))
	}

	startupStats := broadcaster.Stats()
	log.Printf(
		"v8-h264 (Pulse v8 · %s · %s · Wire 0x06 · Cursor 0x09 · QUIC+AdaptiveFEC · IntraRefresh=%v · HideRemoteCursor=%v · encoder=%s · capture=%s) listening on %s (%s %dx%d@%dfps preset=%s crf=%.1f max=%dkbps)",
		startupStats.Profile,
		startupStats.Codec,
		*intraRefresh,
		*hideRemoteCursor,
		startupStats.EncoderBackend,
		startupStats.CaptureBackend,
		*listenAddr,
		*display,
		width,
		height,
		*frameRate,
		*preset,
		*baseCRF,
		*maxKbps,
	)
	if err := http.ListenAndServe(*listenAddr, handler); err != nil {
		_, _ = fmt.Fprintf(stderr, "v8-h264: server error: %v\n", err)
		return 1
	}
	return 0
}

func dispatchCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runServeCmd(nil, stdout, stderr)
	}
	switch args[0] {
	case "serve":
		return runServeCmd(args[1:], stdout, stderr)
	case "doctor":
		return runDoctorCmd(args[1:], stdout, stderr)
	case "version", "-version", "--version":
		_, _ = fmt.Fprintln(stdout, formatVersionLine())
		return 0
	case "help", "-h", "--help":
		printCLIUsage(stdout)
		return 0
	default:
		if strings.HasPrefix(args[0], "-") {
			return runServeCmd(args, stdout, stderr)
		}
		_, _ = fmt.Fprintf(stderr, "pulse: unknown subcommand %q\n\n", args[0])
		printCLIUsage(stderr)
		return 2
	}
}

func main() {
	os.Exit(dispatchCLI(os.Args[1:], os.Stdout, os.Stderr))
}

// AudioCaptureOptions configures live PipeWire/PulseAudio or synthetic --demo-audio capture.
type AudioCaptureOptions struct {
	Enabled    bool
	DemoAudio  bool
	Device     string
	PwCatPath  string
	ParecPath  string
	SampleRate int
	Channels   int
	FrameMs    int
	DemoFreqHz float64
}

func normalizeAudioCaptureOptions(opts AudioCaptureOptions) AudioCaptureOptions {
	if opts.SampleRate <= 0 {
		opts.SampleRate = AudioDefaultSampleRate
	}
	if opts.Channels <= 0 {
		opts.Channels = AudioDefaultChannels
	}
	if opts.FrameMs <= 0 {
		opts.FrameMs = AudioDefaultFrameMs
	}
	if opts.DemoFreqHz <= 0 {
		opts.DemoFreqHz = 440.0
	}
	return opts
}

func buildPwCatArgs(device string, sampleRate, channels, frameMs int) []string {
	args := []string{
		"--record",
		"--raw",
		"--format=s16",
		"--rate=" + strconv.Itoa(sampleRate),
		"--channels=" + strconv.Itoa(channels),
		"--latency=" + strconv.Itoa(frameMs) + "ms",
		"-P", "stream.capture.sink=true",
	}
	if dev := strings.TrimSpace(device); dev != "" {
		args = append(args, "--target="+dev)
	}
	return append(args, "-")
}

func buildParecArgs(device string, sampleRate, channels, frameMs int) []string {
	args := []string{
		"--format=s16le",
		"--rate=" + strconv.Itoa(sampleRate),
		"--channels=" + strconv.Itoa(channels),
		"--latency-msec=" + strconv.Itoa(frameMs),
	}
	if dev := strings.TrimSpace(device); dev != "" {
		args = append(args, "--device="+dev)
	}
	return args
}

// NewLiveAudioBroadcaster creates a DesktopAudioBroadcaster wired to either the synthetic
// 440 Hz stereo --demo-audio source or platform live audio capture (PipeWire pw-cat / PulseAudio
// parec on Linux). Returns a clean 0% CPU no-op broadcaster if disabled or no daemon exists.
func NewLiveAudioBroadcaster(opts AudioCaptureOptions, ptsFn func() uint64) *DesktopAudioBroadcaster {
	opts = normalizeAudioCaptureOptions(opts)
	if !opts.Enabled && !opts.DemoAudio {
		return NewDesktopAudioBroadcaster(AudioConfig{
			SampleRate: opts.SampleRate,
			Channels:   opts.Channels,
			FrameMs:    opts.FrameMs,
			ParecPath:  "none",
			PTSFunc:    ptsFn,
		})
	}
	src, err := openPlatformAudioSource(opts)
	if err != nil || src == nil {
		return NewDesktopAudioBroadcaster(AudioConfig{
			SampleRate: opts.SampleRate,
			Channels:   opts.Channels,
			FrameMs:    opts.FrameMs,
			ParecPath:  "none",
			PTSFunc:    ptsFn,
		})
	}
	var opusEnc *DynamicOpusEncoder
	var payloadEnc AudioPayloadEncoder
	if !opts.DemoAudio {
		if enc, opusErr := TryOpenDynamicOpusEncoder(opts.SampleRate, opts.Channels, OpusDefaultBitrateBps); opusErr == nil {
			opusEnc = enc
			payloadEnc = enc.Encode
			log.Printf("v8-audio: Opus compression enabled via libopus (%dkbps, ~16x smaller than PCM16)", OpusDefaultBitrateBps/1000)
		}
	}
	ab := NewDesktopAudioBroadcaster(AudioConfig{
		SampleRate: opts.SampleRate,
		Channels:   opts.Channels,
		FrameMs:    opts.FrameMs,
		Source:     src,
		Encoder:    payloadEnc,
		PTSFunc:    ptsFn,
	})
	if opusEnc != nil {
		ab.SetOnClose(func() { _ = opusEnc.Close() })
	}
	return ab
}
