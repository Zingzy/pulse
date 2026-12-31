package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func parseGeometry(geom string) (int, int) {
	g := strings.ToLower(strings.TrimSpace(geom))
	if g == "retina" || g == "native" {
		return MainDisplayRetinaDimensions()
	}
	parts := strings.Split(g, "x")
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

func envIntOr(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return v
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

func parseCodecFlag(raw string) FrameCodec {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "h264", "avc", "h.264":
		return CodecTypeH264
	default:
		return CodecTypeHEVC
	}
}

func parseChromaFlag(raw string) ChromaMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "420", "4:2:0":
		return Chroma420
	default:
		return Chroma444
	}
}

func resolveWTListenAddr(httpListenAddr string, wtPort int) string {
	host := "0.0.0.0"
	if h, _, err := net.SplitHostPort(httpListenAddr); err == nil && h != "" {
		host = h
	}
	return net.JoinHostPort(host, strconv.Itoa(wtPort))
}

func displayHostForBanner(listenAddr string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return listenAddr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// resolveSubcommand splits CLI args into subcommand ("serve", "doctor", "version", "help")
// and remaining flags. Bare `pulse [flags]` defaults to "serve".
func resolveSubcommand(args []string) (string, []string) {
	if len(args) == 0 {
		return "serve", nil
	}
	switch args[0] {
	case "serve":
		return "serve", args[1:]
	case "doctor":
		return "doctor", args[1:]
	case "version", "-v", "--version":
		return "version", args[1:]
	case "help":
		return "help", args[1:]
	default:
		return "serve", args
	}
}

func printRootUsage(w io.Writer) {
	fmt.Fprintf(w, "Pulse GPU Host (%s)\n\n", PulseVersion)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  pulse serve [flags]    Start the GPU streaming host (default if subcommand omitted)")
	fmt.Fprintln(w, "  pulse doctor [flags]   Check VideoToolbox HW (H.264/HEVC/HEVC 4:4:4), Retina, TCC, and QUIC UDP")
	fmt.Fprintln(w, "  pulse version          Print version and protocol build info")
	fmt.Fprintln(w, "\nRun `pulse serve --help` or `pulse doctor --help` for subcommand flags.")
}

func runDoctorCmd(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stdout)
	wtPort := fs.Int("wt-port", envIntOr("PULSE_WT_PORT", WebTransportDefaultPort), "UDP port to probe for HTTP/3 WebTransport QUIC bind (0 for ephemeral)")
	asJSON := fs.Bool("json", false, "output doctor report as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rep := RunDoctor(*wtPort)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		_, _ = io.WriteString(stdout, FormatDoctorReport(rep))
	}
	if !rep.Ready {
		return 1
	}
	return 0
}

func runServeCmd(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listenAddr := fs.String("listen", "0.0.0.0:18774", "HTTP/WebSocket listen address")
	portFlag := fs.Int("port", 0, "HTTP/WebSocket port shorthand (sets --listen 0.0.0.0:<port>)")
	wtPort := fs.Int("wt-port", envIntOr("PULSE_WT_PORT", WebTransportDefaultPort), "HTTP/3 WebTransport QUIC UDP port (0 for ephemeral, -1 to disable)")
	noWT := fs.Bool("no-wt", false, "disable HTTP/3 WebTransport QUIC UDP server (WebSocket only)")
	tokenFlag := fs.String("token", "", "static auth token (overrides PULSE_TOKEN; auto-generated 32-char URL-safe token if unset)")
	noAuth := fs.Bool("no-auth", false, "disable token authentication (unsafe on untrusted networks)")
	geometry := fs.String("geometry", envOr("PULSE_GEOMETRY", "1920x1080"), "capture geometry (WxH, or 'retina' for native HiDPI backing pixels)")
	frameRate := fs.Int("fps", 60, "target capture frame rate (e.g. 60 or 120 for ProMotion)")
	codecFlag := fs.String("codec", "hevc", "hardware video codec: hevc (default, Apple Silicon 4:4:4) or h264")
	chromaFlag := fs.String("chroma", "444", "hardware chroma subsampling: 444 (default for hevc) or 420 (default when --codec h264)")
	bitrateKbps := fs.Int("bitrate", DefaultBitrateKbps, "target average bitrate in kbps")
	maxKbps := fs.Int("max-kbps", DefaultMaxKbps, "burst data rate limit in kbps")
	baseCRF := fs.Float64("crf", float64(DefaultBaseCRF), "base CRF telemetry value")
	demoMode := fs.Bool("demo", false, "stream synthetic animated 60/120fps IOSurface CVPixelBuffers with glass-to-glass latency barcode through real hardware VideoToolbox")
	adaptiveScale := fs.Bool("adaptive-scale", false, "on Retina 120 Hz, smoothly step encode resolution down to 2560x1664 when rolling HW encode exceeds 7.4ms and snap back to full Retina after 180ms settle")
	audioEnabled := fs.Bool("audio", false, "enable live macOS ScreenCaptureKit 48kHz stereo system audio streaming over Pulse 0x04")
	demoAudio := fs.Bool("demo-audio", false, "enable synthetic 48kHz stereo 440Hz sine wave audio generator over Pulse 0x04 (off-screen safe)")
	hideRemoteCursor := fs.Bool("hide-remote-cursor", envBoolOr("PULSE_HIDE_REMOTE_CURSOR", true), "hide cursor inside ScreenCaptureKit video frames (showsCursor=NO) when using the 0x09 hardware cursor plane")
	allowInput := fs.Bool("allow-input", false, "enable real macOS CGEvent mouse/scroll/keyboard injection (default false for view-only safety)")
	checkPerms := fs.Bool("check-permissions", false, "print macOS TCC Screen Recording and Accessibility status and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *portFlag > 0 {
		*listenAddr = fmt.Sprintf("0.0.0.0:%d", *portFlag)
	}

	if *checkPerms {
		rw, rh := MainDisplayRetinaDimensions()
		fmt.Printf("screen_recording=%v accessibility=%v retina=%dx%d\n", PreflightScreenCapture(), PreflightAccessibility(), rw, rh)
		return 0
	}

	chromaExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "chroma" {
			chromaExplicit = true
		}
	})

	width, height := parseGeometry(*geometry)
	codec := parseCodecFlag(*codecFlag)
	chroma := parseChromaFlag(*chromaFlag)
	if !chromaExplicit && codec == CodecTypeH264 {
		// Apple Silicon VideoToolbox AVE supports hardware 4:4:4 on HEVC, not H.264;
		// default `--codec h264` cleanly to 4:2:0 unless `--chroma` is explicitly set.
		chroma = Chroma420
	}

	authCfg, err := ResolveTokenAuth(*tokenFlag, *noAuth)
	if err != nil {
		log.Printf("pulse-v8-gpu: auth init failed: %v", err)
		return 1
	}

	if !*demoMode && !PreflightScreenCapture() {
		log.Printf(
			"pulse-v8-gpu: WARNING — macOS Screen Recording permission is not granted. Enable Screen Recording in System Settings -> Privacy & Security -> Screen & System Audio Recording, or restart with --demo for synthetic hardware VideoToolbox streaming.",
		)
	}

	broadcaster := NewV8Broadcaster(BroadcasterConfig{
		Width:          width,
		Height:         height,
		FPS:            *frameRate,
		Codec:          codec,
		Chroma:         chroma,
		BitrateKbps:    *bitrateKbps,
		MaxBitrateKbps: *maxKbps,
		BaseCRF:        float32(*baseCRF),
		Demo:           *demoMode,
		AllowInput:     *allowInput,
		AdaptiveScale:  *adaptiveScale,
		Audio:            *audioEnabled,
		DemoAudio:        *demoAudio,
		HideRemoteCursor: *hideRemoteCursor,
	})
	defer broadcaster.Close()

	injector := NewPlatformInputInjector(*allowInput)
	defer injector.Close()
	injector.ReleaseAll()

	var wtServer *WebTransportV8Server
	if !*noWT && *wtPort >= 0 {
		wtAddr := resolveWTListenAddr(*listenAddr, *wtPort)
		srvWT, wtErr := NewWebTransportV8Server(WebTransportV8Config{
			ListenAddr: wtAddr,
			Auth:       authCfg,
			Host:       broadcaster,
			Injector:   injector,
			PacerConfig: PacerConfig{
				FPS: *frameRate,
			},
		})
		if wtErr != nil {
			log.Printf("pulse-v8-gpu: WebTransport QUIC init warning: %v (continuing with /ws)", wtErr)
		} else if startErr := srvWT.Start(); startErr != nil {
			log.Printf("pulse-v8-gpu: WebTransport QUIC bind warning on %s: %v (continuing with /ws)", wtAddr, startErr)
		} else {
			wtServer = srvWT
			broadcaster.SetWebTransportServer(wtServer)
			defer func() { _ = wtServer.Close() }()
		}
	}

	mux := NewHTTPMux(broadcaster, injector, WithAuth(authCfg), WithWebTransport(wtServer))
	srv := &http.Server{
		Addr:    *listenAddr,
		Handler: mux,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Printf("pulse-v8-gpu: shutting down...")
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	hello := broadcaster.BuildHello()
	mode := "live-screencapturekit"
	if *demoMode {
		mode = "demo-cvpixelbuffer"
	}
	wtBanner := "disabled"
	if wtServer != nil {
		wtBanner = fmt.Sprintf("udp:%d sha256=%s", wtServer.Port(), wtServer.CertHashSHA256Base64())
	}
	audioBanner := "off"
	if *demoAudio {
		audioBanner = "demo-440hz-0x04"
	} else if *audioEnabled {
		audioBanner = "sck-48k-0x04"
	}
	log.Printf(
		"pulse-v8-gpu (%s · codec=%s profile=%s chroma=%s · adaptive_scale=%v · audio=%s · hide_cursor=%v · input=%v · Wire 0x06 + 0x04 Audio + 0x09 Cursor + QUIC 0x53 Blood Cauchy FEC · auth=%s · wt=%s) listening on http://%s (%dx%d@%dfps bitrate=%dkbps max=%dkbps)",
		mode,
		hello.Codec,
		hello.Profile,
		chroma,
		*adaptiveScale,
		audioBanner,
		*hideRemoteCursor,
		*allowInput,
		authCfg.Source(),
		wtBanner,
		*listenAddr,
		width,
		height,
		*frameRate,
		*bitrateKbps,
		*maxKbps,
	)
	if authCfg.Enabled() {
		log.Printf("pulse-v8-gpu: open http://%s/?token=%s", displayHostForBanner(*listenAddr), authCfg.Token())
	}

	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Printf("pulse-v8-gpu: server error: %v", err)
		return 1
	}
	return 0
}

func main() {
	sub, rest := resolveSubcommand(os.Args[1:])
	switch sub {
	case "version":
		fmt.Println(FormatVersionString())
	case "doctor":
		os.Exit(runDoctorCmd(rest, os.Stdout))
	case "help":
		printRootUsage(os.Stdout)
	default:
		os.Exit(runServeCmd(rest))
	}
}
