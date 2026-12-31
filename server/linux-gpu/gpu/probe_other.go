//go:build !linux

package gpu

import (
	"fmt"
	"runtime"
)

// ProbeLinuxGPU reports Linux GPU/capture probe structure on non-Linux hosts (macOS/Windows)
// so `pulse-linux-gpu doctor` and cross-platform tests run cleanly anywhere.
func ProbeLinuxGPU() GPUCapabilities {
	hostDetail := fmt.Sprintf("unavailable on %s/%s (requires Linux kernel + userspace runtime)", runtime.GOOS, runtime.GOARCH)
	caps := GPUCapabilities{
		Version:     PulseLinuxVersion,
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		GoVersion:   runtime.Version(),
		SessionType: runtime.GOOS,
		CaptureBackends: []CaptureBackendInfo{
			{
				Name:      "pipewire-dmabuf",
				Available: false,
				ZeroCopy:  true,
				Detail:    hostDetail,
			},
			{
				Name:      "x11-shm",
				Available: false,
				ZeroCopy:  false,
				Detail:    hostDetail,
			},
		},
		EncoderBackends: []EncoderBackendInfo{
			{
				Name:            "nvenc",
				Available:       false,
				Hardware:        true,
				ZeroCopyDMABuf:  false,
				SupportsH264:    false,
				SupportsH264444: false,
				SupportsHEVC:    false,
				SupportsHEVC444: false,
				LibraryPath:     "libnvidia-encode.so.1",
				Detail:          hostDetail,
			},
			{
				Name:            "vaapi",
				Available:       false,
				Hardware:        true,
				ZeroCopyDMABuf:  false,
				SupportsH264:    false,
				SupportsH264444: false,
				SupportsHEVC:    false,
				SupportsHEVC444: false,
				LibraryPath:     "libva.so.2",
				Detail:          hostDetail,
			},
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
		DRMRenderNodes: []DRMRenderNodeInfo{},
	}

	SelectBestPipeline(&caps)
	return caps
}
