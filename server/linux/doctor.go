package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os/exec"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/damage"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xfixes"
	"github.com/jezek/xgb/xproto"

	"pulse-linux-gpu/gpu"
	"pulse-v8-daemon/webui"
)

var (
	pulseVersion = "8.0.0"
	pulseCommit  = "dev"
)

// DoctorCheck represents one diagnostic check row printed by `pulse doctor`.
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok, warn, fail, skip
	Detail string `json:"detail"`
}

func formatVersionLine() string {
	return fmt.Sprintf(
		"pulse v%s (%s %s/%s, %s, cgo_capture=%v, codec=%s, fec_wasm=%dB)",
		pulseVersion,
		pulseCommit,
		runtime.GOOS,
		runtime.GOARCH,
		runtime.Version(),
		pulseNativeCaptureCGO,
		CodecHigh444,
		len(webui.FecWasm),
	)
}

func checkEmbeddedFecWasm() DoctorCheck {
	raw := webui.FecWasm
	if len(raw) < 8 || !bytes.Equal(raw[:4], []byte{0x00, 'a', 's', 'm'}) {
		return DoctorCheck{
			Name:   "fec-wasm",
			Status: "fail",
			Detail: fmt.Sprintf("missing or invalid embedded pulse-fec.wasm (%d bytes)", len(raw)),
		}
	}
	sum := sha256.Sum256(raw)
	return DoctorCheck{
		Name:   "fec-wasm",
		Status: "ok",
		Detail: fmt.Sprintf("%.2f KiB (%d B, sha256=%s)", float64(len(raw))/1024.0, len(raw), hex.EncodeToString(sum[:6])),
	}
}

func checkLibx264() DoctorCheck {
	pkgCfg, err := exec.LookPath("pkg-config")
	if err != nil {
		return DoctorCheck{
			Name:   "libx264",
			Status: "warn",
			Detail: "pkg-config not found on PATH",
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, pkgCfg, "--modversion", "x264").CombinedOutput()
	if err != nil {
		return DoctorCheck{
			Name:   "libx264",
			Status: "warn",
			Detail: "x264 pkg-config metadata not found",
		}
	}
	ver := strings.TrimSpace(string(out))
	return DoctorCheck{
		Name:   "libx264",
		Status: "ok",
		Detail: fmt.Sprintf("version %s (High 4:4:4 Predictive)", ver),
	}
}

func checkUDPQUIC(wtListen string) DoctorCheck {
	probeAddr := "127.0.0.1:0"
	udpAddr, err := net.ResolveUDPAddr("udp", probeAddr)
	if err != nil {
		return DoctorCheck{Name: "udp-quic", Status: "fail", Detail: err.Error()}
	}
	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return DoctorCheck{Name: "udp-quic", Status: "fail", Detail: fmt.Sprintf("bind failed: %v", err)}
	}
	localPort := 0
	if la, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		localPort = la.Port
	}
	_ = conn.Close()

	_, certHash, leaf, err := GenerateWebTransportCert(WebTransportDefaultCertValidity)
	if err != nil {
		return DoctorCheck{Name: "udp-quic", Status: "fail", Detail: fmt.Sprintf("cert gen failed: %v", err)}
	}
	target := strings.TrimSpace(wtListen)
	if target == "" {
		target = "disabled"
	}
	return DoctorCheck{
		Name:   "udp-quic",
		Status: "ok",
		Detail: fmt.Sprintf("bind ok (probe=:%d, target=%s, p256=%dd, fp=%s)",
			localPort, target, int(leaf.NotAfter.Sub(leaf.NotBefore).Hours()/24), hex.EncodeToString(certHash[:6])),
	}
}

func checkSTUNNAT(wtListen string) DoctorCheck {
	const name = "stun-nat"
	if envBoolOr("PULSE_DISABLE_STUN", false) {
		return DoctorCheck{
			Name:   name,
			Status: "skip",
			Detail: "STUN / NAT Traversal disabled (PULSE_DISABLE_STUN=1)",
		}
	}
	if strings.TrimSpace(wtListen) == "" {
		return DoctorCheck{
			Name:   name,
			Status: "skip",
			Detail: "STUN / NAT Traversal skipped (WebTransport UDP disabled)",
		}
	}

	udpAddr, err := net.ResolveUDPAddr("udp4", "0.0.0.0:0")
	if err != nil {
		return DoctorCheck{Name: name, Status: "skip", Detail: fmt.Sprintf("udp resolve skipped: %v", err)}
	}
	conn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		return DoctorCheck{Name: name, Status: "skip", Detail: fmt.Sprintf("udp probe unavailable: %v", err)}
	}
	demux := NewStunDemuxConn(conn)
	defer func() { _ = demux.Close() }()

	res := demux.DiscoverNAT(context.Background(), DefaultSTUNServers, DefaultSTUNTimeout)
	switch res.NATType {
	case NATTypeOpen, NATTypeEndpointIndependent:
		return DoctorCheck{
			Name:   name,
			Status: "ok",
			Detail: fmt.Sprintf("public=%s nat=%s rtt=%.1fms (direct WAN UDP QUIC hole-punch ready)",
				res.PublicAddr, res.NATType, res.STUNRTTMs),
		}
	case NATTypeSymmetric:
		return DoctorCheck{
			Name:   name,
			Status: "warn",
			Detail: fmt.Sprintf("public=%s nat=%s rtt=%.1fms (symmetric NAT; /ws fallback recommended)",
				res.PublicAddr, res.NATType, res.STUNRTTMs),
		}
	default:
		return DoctorCheck{
			Name:   name,
			Status: "skip",
			Detail: "offline or UDP STUN unreachable (nat=local-only; /ws fallback active)",
		}
	}
}

func checkX11Extensions(display string) []DoctorCheck {
	// Never probe an X11 display on non-Linux hosts (avoids triggering XQuartz on macOS).
	if runtime.GOOS != "linux" {
		return []DoctorCheck{
			{Name: "x11-display", Status: "skip", Detail: fmt.Sprintf("%s host (X11 capture runs on Linux)", runtime.GOOS)},
			{Name: "x11-extensions", Status: "skip", Detail: "XDamage/XFixes/XRandR checked on Linux"},
		}
	}
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return []DoctorCheck{
			{Name: "x11-display", Status: "warn", Detail: fmt.Sprintf("display %s unreachable: %v", display, err)},
			{Name: "x11-extensions", Status: "skip", Detail: "display unavailable"},
		}
	}
	defer conn.Close()

	setup := xprotoScreenSummary(conn)

	extParts := make([]string, 0, 3)
	missing := 0
	if err := damage.Init(conn); err == nil {
		if rep, qErr := damage.QueryVersion(conn, 1, 1).Reply(); qErr == nil {
			extParts = append(extParts, fmt.Sprintf("XDamage=%d.%d", rep.MajorVersion, rep.MinorVersion))
		} else {
			extParts = append(extParts, "XDamage=missing")
			missing++
		}
	} else {
		extParts = append(extParts, "XDamage=missing")
		missing++
	}
	if err := xfixes.Init(conn); err == nil {
		if rep, qErr := xfixes.QueryVersion(conn, 5, 0).Reply(); qErr == nil {
			extParts = append(extParts, fmt.Sprintf("XFixes=%d.%d", rep.MajorVersion, rep.MinorVersion))
		} else {
			extParts = append(extParts, "XFixes=missing")
			missing++
		}
	} else {
		extParts = append(extParts, "XFixes=missing")
		missing++
	}
	if err := randr.Init(conn); err == nil {
		if rep, qErr := randr.QueryVersion(conn, 1, 5).Reply(); qErr == nil {
			extParts = append(extParts, fmt.Sprintf("XRandR=%d.%d", rep.MajorVersion, rep.MinorVersion))
		} else {
			extParts = append(extParts, "XRandR=missing")
			missing++
		}
	} else {
		extParts = append(extParts, "XRandR=missing")
		missing++
	}

	extStatus := "ok"
	if missing > 0 {
		extStatus = "warn"
	}
	return []DoctorCheck{
		{Name: "x11-display", Status: "ok", Detail: fmt.Sprintf("%s (%s)", display, setup)},
		{Name: "x11-extensions", Status: extStatus, Detail: strings.Join(extParts, ", ")},
	}
}

func xprotoScreenSummary(conn *xgb.Conn) string {
	setup := xproto.Setup(conn)
	if setup == nil || len(setup.Roots) == 0 {
		return "connected"
	}
	scr := setup.Roots[0]
	return fmt.Sprintf("%dx%d depth=%d", scr.WidthInPixels, scr.HeightInPixels, scr.RootDepth)
}

func checkLinuxGPU() DoctorCheck {
	return formatLinuxGPUDoctorCheck(gpu.ProbeLinuxGPU())
}

func formatLinuxGPUDoctorCheck(caps gpu.GPUCapabilities) DoctorCheck {
	const name = "linux-gpu"

	encState := func(backendName string) (gpu.EncoderBackendInfo, bool) {
		for _, e := range caps.EncoderBackends {
			if e.Name == backendName {
				return e, true
			}
		}
		return gpu.EncoderBackendInfo{}, false
	}
	capState := func(backendName string) (gpu.CaptureBackendInfo, bool) {
		for _, c := range caps.CaptureBackends {
			if c.Name == backendName {
				return c, true
			}
		}
		return gpu.CaptureBackendInfo{}, false
	}

	nvenc, _ := encState("nvenc")
	vaapi, _ := encState("vaapi")
	x264, _ := encState("libx264-444")
	pw, _ := capState("pipewire-dmabuf")
	x11, _ := capState("x11-shm")

	nvencStr := "off"
	if nvenc.Available {
		if nvenc.SupportsHEVC444 || nvenc.SupportsH264444 {
			nvencStr = "ok(444)"
		} else {
			nvencStr = "ok"
		}
	}
	vaapiStr := "off"
	if vaapi.Available {
		if vaapi.DevicePath != "" {
			vaapiStr = fmt.Sprintf("ok(%s)", vaapi.DevicePath)
		} else {
			vaapiStr = "ok"
		}
	}
	pwStr := "off"
	if pw.Available {
		pwStr = "ok(dmabuf)"
	}
	x11Str := "off"
	if x11.Available {
		x11Str = "ok"
	}
	x264Str := "off"
	if x264.Available {
		x264Str = "fallback"
	}

	preferred := caps.PreferredEncoder
	if preferred == "" {
		preferred = "libx264-444"
	}
	if caps.OS != "linux" {
		return DoctorCheck{
			Name:   name,
			Status: "skip",
			Detail: fmt.Sprintf(
				"nvenc=%s vaapi=%s pipewire=%s x11=%s x264=%s (preferred=%s, %s/%s host)",
				nvencStr, vaapiStr, pwStr, x11Str, x264Str, preferred, caps.OS, caps.Arch,
			),
		}
	}

	if nvenc.Available || vaapi.Available {
		mode := "host-upload"
		if caps.ZeroCopyReady {
			mode = "zero-copy"
		}
		return DoctorCheck{
			Name:   name,
			Status: "ok",
			Detail: fmt.Sprintf(
				"nvenc=%s vaapi=%s pipewire=%s x11=%s x264=%s (preferred=%s->%s, %s %s, %s)",
				nvencStr, vaapiStr, pwStr, x11Str, x264Str,
				caps.PreferredCapture, preferred, caps.RecommendedCodec, caps.RecommendedChroma, mode,
			),
		}
	}

	return DoctorCheck{
		Name:   name,
		Status: "warn",
		Detail: fmt.Sprintf(
			"nvenc=%s vaapi=%s pipewire=%s x11=%s x264=%s (preferred=%s, software fallback)",
			nvencStr, vaapiStr, pwStr, x11Str, x264Str, preferred,
		),
	}
}

// RunDoctorChecks collects all Pulse v8 runtime checks safely without touching host input/focus.
func RunDoctorChecks(display, wtListen string) []DoctorCheck {
	checks := make([]DoctorCheck, 0, 8)
	checks = append(checks, DoctorCheck{
		Name:   "platform",
		Status: "ok",
		Detail: fmt.Sprintf("%s/%s (%s, cgo_capture=%v)", runtime.GOOS, runtime.GOARCH, runtime.Version(), pulseNativeCaptureCGO),
	})
	checks = append(checks, checkX11Extensions(display)...)
	checks = append(checks, checkLinuxGPU())
	checks = append(checks, checkLibx264())
	checks = append(checks, checkEmbeddedFecWasm())
	checks = append(checks, checkUDPQUIC(wtListen))
	checks = append(checks, checkSTUNNAT(wtListen))
	return checks
}

func runDoctorCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	display := fs.String("display", envOr("DISPLAY", ":99"), "X11 display to probe on Linux")
	wtListen := fs.String("wt-listen", envOr("PULSE_WT_LISTEN", WebTransportDefaultListenAddr), "HTTP/3 WebTransport QUIC UDP address")
	jsonOut := fs.Bool("json", false, "output check results as JSON")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	checks := RunDoctorChecks(*display, *wtListen)
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(checks)
	} else {
		tw := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "CHECK\tSTATUS\tDETAIL")
		for _, c := range checks {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", c.Name, c.Status, c.Detail)
		}
		_ = tw.Flush()
	}

	for _, c := range checks {
		if c.Status == "fail" {
			return 1
		}
	}
	return 0
}
