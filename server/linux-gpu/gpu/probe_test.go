package gpu

import (
	"strings"
	"testing"
)

func TestSelectBestPipelineAndTableFormatting(t *testing.T) {
	// Case 1: Wayland PipeWire DMA-BUF + NVIDIA NVENC 4:4:4 -> zero-copy HEVC 4:4:4.
	nvencCaps := GPUCapabilities{
		Version:     PulseLinuxVersion,
		OS:          "linux",
		Arch:        "amd64",
		GoVersion:   "go1.24.0",
		SessionType: "wayland",
		CaptureBackends: []CaptureBackendInfo{
			{Name: "pipewire-dmabuf", Available: true, ZeroCopy: true, Detail: "portal + pw_stream ok"},
			{Name: "x11-shm", Available: false, ZeroCopy: false, Detail: "unset"},
		},
		EncoderBackends: []EncoderBackendInfo{
			{
				Name:            "nvenc",
				Available:       true,
				Hardware:        true,
				ZeroCopyDMABuf:  true,
				SupportsH264:    true,
				SupportsH264444: true,
				SupportsHEVC:    true,
				SupportsHEVC444: true,
				DevicePath:      "/dev/nvidia0",
				Detail:          "libnvidia-encode.so.1 ok",
			},
			{Name: "vaapi", Available: false, Hardware: true},
			{Name: "libx264-444", Available: true, Hardware: false, SupportsH264: true, SupportsH264444: true},
		},
	}
	SelectBestPipeline(&nvencCaps)
	if !nvencCaps.ZeroCopyReady || nvencCaps.PreferredCapture != "pipewire-dmabuf" ||
		nvencCaps.PreferredEncoder != "nvenc" || nvencCaps.RecommendedCodec != CodecTypeHEVC ||
		nvencCaps.RecommendedChroma != Chroma444 {
		t.Fatalf("unexpected NVENC zero-copy selection: %+v", nvencCaps)
	}
	tbl := FormatCapabilitiesTable(nvencCaps)
	if !strings.Contains(tbl, "ZERO-COPY READY") || !strings.Contains(tbl, "H264:444,HEVC:444") {
		t.Fatalf("unexpected doctor table:\n%s", tbl)
	}

	// Case 2: Wayland PipeWire DMA-BUF + AMD VAAPI (H.264/HEVC 4:2:0) -> zero-copy HEVC 4:2:0.
	amdCaps := GPUCapabilities{
		Version:     PulseLinuxVersion,
		OS:          "linux",
		Arch:        "amd64",
		SessionType: "wayland",
		CaptureBackends: []CaptureBackendInfo{
			{Name: "pipewire-dmabuf", Available: true, ZeroCopy: true},
		},
		EncoderBackends: []EncoderBackendInfo{
			{Name: "nvenc", Available: false, Hardware: true},
			{
				Name:           "vaapi",
				Available:      true,
				Hardware:       true,
				ZeroCopyDMABuf: true,
				SupportsH264:   true,
				SupportsHEVC:   true,
				DevicePath:     "/dev/dri/renderD128",
			},
			{Name: "libx264-444", Available: true, Hardware: false, SupportsH264: true, SupportsH264444: true},
		},
		DRMRenderNodes: []DRMRenderNodeInfo{
			{Path: "/dev/dri/renderD128", Name: "renderD128", Driver: "amdgpu", Vendor: "AMD", DeviceID: "0x744c", Readable: true},
		},
	}
	SelectBestPipeline(&amdCaps)
	if !amdCaps.ZeroCopyReady || amdCaps.PreferredEncoder != "vaapi" ||
		amdCaps.RecommendedCodec != CodecTypeHEVC || amdCaps.RecommendedChroma != Chroma420 {
		t.Fatalf("unexpected AMD VAAPI selection: %+v", amdCaps)
	}
	amdTbl := FormatCapabilitiesTable(amdCaps)
	if !strings.Contains(amdTbl, "DRM RENDER NODES") || !strings.Contains(amdTbl, "amdgpu") {
		t.Fatalf("expected DRM render node section in table:\n%s", amdTbl)
	}

	// Case 3: X11 MIT-SHM + NVENC -> HW encode ready (host upload, ZeroCopyReady=false).
	x11Caps := GPUCapabilities{
		SessionType: "x11",
		CaptureBackends: []CaptureBackendInfo{
			{Name: "pipewire-dmabuf", Available: false, ZeroCopy: true},
			{Name: "x11-shm", Available: true, ZeroCopy: false},
		},
		EncoderBackends: []EncoderBackendInfo{
			{Name: "nvenc", Available: true, Hardware: true, ZeroCopyDMABuf: true, SupportsH264: true, SupportsH264444: true},
		},
	}
	SelectBestPipeline(&x11Caps)
	if x11Caps.ZeroCopyReady || x11Caps.PreferredCapture != "x11-shm" || x11Caps.PreferredEncoder != "nvenc" {
		t.Fatalf("unexpected X11+NVENC selection: %+v", x11Caps)
	}
	if !strings.Contains(x11Caps.Summary, "HW ENCODE READY") {
		t.Fatalf("unexpected summary: %q", x11Caps.Summary)
	}
}
