//go:build linux

package gpu

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ProbeLinuxGPU detects available Linux capture (PipeWire DMA-BUF, X11 MIT-SHM)
// and GPU encoders (NVENC via libnvidia-encode.so.1 + /dev/nvidia0, VAAPI via
// /dev/dri/renderD* + libva.so.2, plus libx264-444 software fallback).
func ProbeLinuxGPU() GPUCapabilities {
	sessionType := detectLinuxSessionType()
	drmNodes := DiscoverDRMRenderNodesFromFS("/dev/dri", "/sys/class/drm")

	caps := GPUCapabilities{
		Version:         PulseLinuxVersion,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		GoVersion:       runtime.Version(),
		SessionType:     sessionType,
		CaptureBackends: []CaptureBackendInfo{probePipeWireCapture(), probeX11SHMCapture()},
		EncoderBackends: []EncoderBackendInfo{
			probeNVENCEncoder(),
			probeVAAPIEncoder(drmNodes),
			{
				Name:            "libx264-444",
				Available:       true,
				Hardware:        false,
				ZeroCopyDMABuf:  false,
				SupportsH264:    true,
				SupportsH264444: true,
				SupportsHEVC:    false,
				SupportsHEVC444: false,
				Detail:          "software CPU fallback (High 4:4:4 Predictive)",
			},
		},
		DRMRenderNodes: drmNodes,
	}

	SelectBestPipeline(&caps)
	return caps
}

func detectLinuxSessionType() string {
	if st := strings.ToLower(strings.TrimSpace(os.Getenv("XDG_SESSION_TYPE"))); st != "" {
		return st
	}
	if strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != "" {
		return "wayland"
	}
	if strings.TrimSpace(os.Getenv("DISPLAY")) != "" {
		return "x11"
	}
	return "headless"
}

func probePipeWireCapture() CaptureBackendInfo {
	waylandDisplay := strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY"))
	runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	dbusAddr := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	pwSocket := ""
	if runtimeDir != "" {
		candidate := filepath.Join(runtimeDir, "pipewire-0")
		if _, err := os.Stat(candidate); err == nil {
			pwSocket = candidate
		}
	}
	libOK, libDetail := probeSharedLibrary("libpipewire-0.3.so.0", "pw_init")

	available := libOK && pwSocket != "" && (waylandDisplay != "" || dbusAddr != "")
	detail := fmt.Sprintf(
		"libpipewire=%v (%s), socket=%s, wayland=%s, portal_dbus=%v",
		libOK,
		libDetail,
		nonEmptyOr(pwSocket, "missing"),
		nonEmptyOr(waylandDisplay, "unset"),
		dbusAddr != "",
	)
	return CaptureBackendInfo{
		Name:      "pipewire-dmabuf",
		Available: available,
		ZeroCopy:  true,
		Detail:    detail,
	}
}

func probeX11SHMCapture() CaptureBackendInfo {
	display := strings.TrimSpace(os.Getenv("DISPLAY"))
	x11OK, x11Detail := probeSharedLibrary("libX11.so.6", "XOpenDisplay")
	extOK, _ := probeSharedLibrary("libXext.so.6", "XShmQueryExtension")
	available := display != "" && x11OK && extOK
	return CaptureBackendInfo{
		Name:      "x11-shm",
		Available: available,
		ZeroCopy:  false,
		Detail:    fmt.Sprintf("DISPLAY=%s, libX11=%v (%s), libXext=%v", nonEmptyOr(display, "unset"), x11OK, x11Detail, extOK),
	}
}

func probeNVENCEncoder() EncoderBackendInfo {
	devPath := ""
	for _, candidate := range []string{"/dev/nvidia0", "/dev/nvidiactl"} {
		if _, err := os.Stat(candidate); err == nil {
			devPath = candidate
			break
		}
	}
	libOK, libDetail := probeSharedLibrary("libnvidia-encode.so.1", "NvEncodeAPICreateInstance")
	cudaOK, _ := probeSharedLibrary("libcuda.so.1", "cuInit")

	available := devPath != "" && libOK
	detail := fmt.Sprintf(
		"device=%s, libnvidia-encode=%v (%s), libcuda=%v (H.264/HEVC 4:4:4 + P1 ULL + IntraRefresh)",
		nonEmptyOr(devPath, "missing"),
		libOK,
		libDetail,
		cudaOK,
	)
	return EncoderBackendInfo{
		Name:            "nvenc",
		Available:       available,
		Hardware:        true,
		ZeroCopyDMABuf:  available && cudaOK,
		SupportsH264:    available,
		SupportsH264444: available,
		SupportsHEVC:    available,
		SupportsHEVC444: available,
		DevicePath:      devPath,
		LibraryPath:     "libnvidia-encode.so.1",
		Detail:          detail,
	}
}

func probeVAAPIEncoder(nodes []DRMRenderNodeInfo) EncoderBackendInfo {
	vaOK, vaDetail := probeSharedLibrary("libva.so.2", "vaInitialize")
	drmOK, drmDetail := probeSharedLibrary("libva-drm.so.2", "vaGetDisplayDRM")

	bestNode := ""
	bestDriver := ""
	for _, n := range nodes {
		if n.Readable {
			bestNode = n.Path
			bestDriver = n.Driver
			break
		}
	}
	if bestNode == "" && len(nodes) > 0 {
		bestNode = nodes[0].Path
		bestDriver = nodes[0].Driver
	}

	available := bestNode != "" && vaOK && drmOK
	// Intel iHD (Gen11+) supports HEVC Main 4:4:4; AMD VAAPI reliably supports H.264 + HEVC 4:2:0.
	hevc444 := available && (bestDriver == "i915" || bestDriver == "xe")

	detail := fmt.Sprintf(
		"node=%s (driver=%s), libva=%v (%s), libva-drm=%v (%s)",
		nonEmptyOr(bestNode, "none"),
		nonEmptyOr(bestDriver, "unknown"),
		vaOK,
		vaDetail,
		drmOK,
		drmDetail,
	)
	return EncoderBackendInfo{
		Name:            "vaapi",
		Available:       available,
		Hardware:        true,
		ZeroCopyDMABuf:  available,
		SupportsH264:    available,
		SupportsH264444: false,
		SupportsHEVC:    available,
		SupportsHEVC444: hevc444,
		DevicePath:      bestNode,
		LibraryPath:     "libva.so.2",
		Detail:          detail,
	}
}
