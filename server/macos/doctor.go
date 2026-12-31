package main

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"strings"

	"pulse-v8-gpu/webui"
)

const PulseVersion = "v8-gpu-1.0.0"

// DoctorCheck represents one diagnostic probe in `pulse doctor`.
type DoctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "PASS", "WARN", "FAIL"
	Detail string `json:"detail"`
}

// DoctorReport summarizes hardware video, display, TCC permissions, and QUIC readiness.
type DoctorReport struct {
	Version         string        `json:"version"`
	OS              string        `json:"os"`
	Arch            string        `json:"arch"`
	GoVersion       string        `json:"go_version"`
	RetinaWidth     int           `json:"retina_width"`
	RetinaHeight    int           `json:"retina_height"`
	ScreenRecording bool          `json:"screen_recording"`
	Accessibility   bool          `json:"accessibility"`
	Checks          []DoctorCheck `json:"checks"`
	Ready           bool          `json:"ready"`
}

// FormatVersionString returns the single-line version banner for `pulse version`.
func FormatVersionString() string {
	return fmt.Sprintf(
		"pulse %s (%s/%s, %s, Wire 0x06 + QUIC 0x53 Blood Cauchy FEC + 0x09 Cursor)",
		PulseVersion,
		runtime.GOOS,
		runtime.GOARCH,
		runtime.Version(),
	)
}

// RunDoctor executes strictly off-screen diagnostics (never opens live ScreenCaptureKit
// or dispatches HID input events).
func RunDoctor(wtPort int) DoctorReport {
	rw, rh := MainDisplayRetinaDimensions()
	sr := PreflightScreenCapture()
	ax := PreflightAccessibility()

	rep := DoctorReport{
		Version:         PulseVersion,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		GoVersion:       runtime.Version(),
		RetinaWidth:     rw,
		RetinaHeight:    rh,
		ScreenRecording: sr,
		Accessibility:   ax,
		Ready:           true,
	}

	// Platform video encoder checks (Apple Silicon VideoToolbox on darwin/cgo).
	rep.Checks = append(rep.Checks, runPlatformDoctorChecks()...)

	// Retina resolution check.
	rep.Checks = append(rep.Checks, DoctorCheck{
		Name:   "Display Retina Resolution",
		Status: "PASS",
		Detail: fmt.Sprintf("%dx%d backing pixels", rw, rh),
	})

	// macOS TCC read-only permission checks.
	if runtime.GOOS == "darwin" {
		if sr {
			rep.Checks = append(rep.Checks, DoctorCheck{
				Name:   "TCC Screen Recording (read-only)",
				Status: "PASS",
				Detail: "granted (live ScreenCaptureKit ready)",
			})
		} else {
			rep.Checks = append(rep.Checks, DoctorCheck{
				Name:   "TCC Screen Recording (read-only)",
				Status: "WARN",
				Detail: "not granted (enable in System Settings -> Privacy & Security, or use --demo)",
			})
		}
		if ax {
			rep.Checks = append(rep.Checks, DoctorCheck{
				Name:   "TCC Accessibility (read-only)",
				Status: "PASS",
				Detail: "granted (input injection ready when --allow-input is set)",
			})
		} else {
			rep.Checks = append(rep.Checks, DoctorCheck{
				Name:   "TCC Accessibility (read-only)",
				Status: "WARN",
				Detail: "not granted (view-only mode unaffected; required only with --allow-input)",
			})
		}
	}

	// UDP QUIC bind + ephemeral ECDSA P-256 certificate check.
	rep.Checks = append(rep.Checks, probeUDPQUICBind(wtPort))

	// Zero-TURN STUN / NAT Traversal discovery check (respects PULSE_DISABLE_STUN=1).
	rep.Checks = append(rep.Checks, probeSTUNNAT(wtPort))

	// Embedded Blood Cauchy FEC WASM check.
	wasmLen := len(webui.FecWasm)
	if wasmLen >= 4 && string(webui.FecWasm[:4]) == "\x00asm" {
		rep.Checks = append(rep.Checks, DoctorCheck{
			Name:   "Embedded Blood Cauchy FEC WASM",
			Status: "PASS",
			Detail: fmt.Sprintf("%d B (%.2f KiB, valid wasm binary)", wasmLen, float64(wasmLen)/1024.0),
		})
	} else {
		rep.Checks = append(rep.Checks, DoctorCheck{
			Name:   "Embedded Blood Cauchy FEC WASM",
			Status: "FAIL",
			Detail: fmt.Sprintf("invalid or missing pulse-fec.wasm (%d B)", wasmLen),
		})
	}

	for _, c := range rep.Checks {
		if c.Status == "FAIL" {
			rep.Ready = false
			break
		}
	}
	return rep
}

func probeUDPQUICBind(wtPort int) DoctorCheck {
	_, certHash, leaf, err := GenerateWebTransportCert(WebTransportDefaultCertValidity)
	if err != nil {
		return DoctorCheck{
			Name:   "HTTP/3 WebTransport QUIC UDP",
			Status: "FAIL",
			Detail: fmt.Sprintf("ECDSA P-256 cert generation failed: %v", err),
		}
	}

	bindAddr := "127.0.0.1:0"
	if wtPort > 0 {
		bindAddr = fmt.Sprintf("127.0.0.1:%d", wtPort)
	}
	udpAddr, err := net.ResolveUDPAddr("udp", bindAddr)
	if err != nil {
		return DoctorCheck{
			Name:   "HTTP/3 WebTransport QUIC UDP",
			Status: "FAIL",
			Detail: fmt.Sprintf("resolve %s: %v", bindAddr, err),
		}
	}
	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		// If the default port is already in use, also verify an ephemeral UDP bind works.
		ephemAddr, _ := net.ResolveUDPAddr("udp", "127.0.0.1:0")
		ephemConn, ephemErr := net.ListenUDP("udp", ephemAddr)
		if ephemErr == nil {
			ephemPort := ephemConn.LocalAddr().(*net.UDPAddr).Port
			_ = ephemConn.Close()
			return DoctorCheck{
				Name:   "HTTP/3 WebTransport QUIC UDP",
				Status: "WARN",
				Detail: fmt.Sprintf("port %d busy (%v), ephemeral UDP :%d bind OK (use --wt-port)", wtPort, err, ephemPort),
			}
		}
		return DoctorCheck{
			Name:   "HTTP/3 WebTransport QUIC UDP",
			Status: "FAIL",
			Detail: fmt.Sprintf("UDP bind failed: %v", err),
		}
	}
	boundPort := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()

	return DoctorCheck{
		Name:   "HTTP/3 WebTransport QUIC UDP",
		Status: "PASS",
		Detail: fmt.Sprintf(
			"UDP bind OK (127.0.0.1:%d), ECDSA P-256 cert valid %.0fd, sha256=%x…",
			boundPort,
			leaf.NotAfter.Sub(leaf.NotBefore).Hours()/24.0,
			certHash[:6],
		),
	}
}

func probeSTUNNAT(wtPort int) DoctorCheck {
	const name = "STUN / NAT Traversal"
	if envBoolOr("PULSE_DISABLE_STUN", false) {
		return DoctorCheck{
			Name:   name,
			Status: "SKIP",
			Detail: "disabled (PULSE_DISABLE_STUN=1)",
		}
	}
	if wtPort < 0 {
		return DoctorCheck{
			Name:   name,
			Status: "SKIP",
			Detail: "skipped (WebTransport UDP disabled)",
		}
	}

	udpAddr, err := net.ResolveUDPAddr("udp4", "0.0.0.0:0")
	if err != nil {
		return DoctorCheck{Name: name, Status: "SKIP", Detail: fmt.Sprintf("udp resolve skipped: %v", err)}
	}
	conn, err := net.ListenUDP("udp4", udpAddr)
	if err != nil {
		return DoctorCheck{Name: name, Status: "SKIP", Detail: fmt.Sprintf("udp probe unavailable: %v", err)}
	}
	demux := NewStunDemuxConn(conn)
	defer func() { _ = demux.Close() }()

	res := demux.DiscoverNAT(context.Background(), DefaultSTUNServers, DefaultSTUNTimeout)
	switch res.NATType {
	case NATTypeOpen, NATTypeEndpointIndependent:
		return DoctorCheck{
			Name:   name,
			Status: "PASS",
			Detail: fmt.Sprintf(
				"public=%s nat=%s rtt=%.1fms (direct WAN UDP QUIC hole-punch ready)",
				res.PublicAddr,
				res.NATType,
				res.STUNRTTMs,
			),
		}
	case NATTypeSymmetric:
		return DoctorCheck{
			Name:   name,
			Status: "WARN",
			Detail: fmt.Sprintf(
				"public=%s nat=%s rtt=%.1fms (symmetric NAT; /ws fallback recommended)",
				res.PublicAddr,
				res.NATType,
				res.STUNRTTMs,
			),
		}
	default:
		return DoctorCheck{
			Name:   name,
			Status: "SKIP",
			Detail: "offline or UDP STUN unreachable (nat=local-only; /ws fallback active)",
		}
	}
}

// FormatDoctorReport renders a crisp human-readable report for `pulse doctor`.
func FormatDoctorReport(rep DoctorReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Pulse GPU Doctor — %s (%s/%s, %s)\n", rep.Version, rep.OS, rep.Arch, rep.GoVersion)
	b.WriteString(strings.Repeat("-", 72) + "\n")
	for _, c := range rep.Checks {
		fmt.Fprintf(&b, "[%-4s] %-34s %s\n", c.Status, c.Name, c.Detail)
	}
	b.WriteString(strings.Repeat("-", 72) + "\n")
	if rep.Ready {
		b.WriteString("Summary: READY (recommended default: pulse serve --codec hevc --chroma 444 --fps 60)\n")
	} else {
		b.WriteString("Summary: DEGRADED (one or more required checks failed)\n")
	}
	return b.String()
}
