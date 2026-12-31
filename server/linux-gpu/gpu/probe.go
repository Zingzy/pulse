package gpu

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

const PulseLinuxVersion = "v8-linux-gpu-1.0.0"

// CaptureBackendInfo describes the availability and zero-copy status of a Linux screen capture path.
type CaptureBackendInfo struct {
	Name      string `json:"name"`
	Available bool   `json:"available"`
	ZeroCopy  bool   `json:"zero_copy"`
	Detail    string `json:"detail"`
}

// EncoderBackendInfo describes a Linux video encoder backend and its 4:2:0 / 4:4:4 capabilities.
type EncoderBackendInfo struct {
	Name            string `json:"name"`
	Available       bool   `json:"available"`
	Hardware        bool   `json:"hardware"`
	ZeroCopyDMABuf  bool   `json:"zero_copy_dmabuf"`
	SupportsH264    bool   `json:"supports_h264"`
	SupportsH264444 bool   `json:"supports_h264_444"`
	SupportsHEVC    bool   `json:"supports_hevc"`
	SupportsHEVC444 bool   `json:"supports_hevc_444"`
	DevicePath      string `json:"device_path,omitempty"`
	LibraryPath     string `json:"library_path,omitempty"`
	Detail          string `json:"detail"`
}

// DRMRenderNodeInfo represents a discovered Linux /dev/dri/renderD* device node.
type DRMRenderNodeInfo struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	NodeIndex int    `json:"node_index"`
	Driver    string `json:"driver,omitempty"`
	VendorID  string `json:"vendor_id,omitempty"`
	DeviceID  string `json:"device_id,omitempty"`
	Vendor    string `json:"vendor,omitempty"`
	Readable  bool   `json:"readable"`
}

// GPUCapabilities is the structured diagnostic report returned by ProbeLinuxGPU() and `doctor`.
type GPUCapabilities struct {
	Version           string               `json:"version"`
	OS                string               `json:"os"`
	Arch              string               `json:"arch"`
	GoVersion         string               `json:"go_version"`
	SessionType       string               `json:"session_type"`
	CaptureBackends   []CaptureBackendInfo `json:"capture_backends"`
	EncoderBackends   []EncoderBackendInfo `json:"encoder_backends"`
	DRMRenderNodes    []DRMRenderNodeInfo  `json:"drm_render_nodes"`
	PreferredCapture  string               `json:"preferred_capture"`
	PreferredEncoder  string               `json:"preferred_encoder"`
	RecommendedCodec  FrameCodec           `json:"recommended_codec"`
	RecommendedChroma ChromaMode           `json:"recommended_chroma"`
	ZeroCopyReady     bool                 `json:"zero_copy_ready"`
	Summary           string               `json:"summary"`
}

// FormatVersionString returns the single-line version banner for `pulse-linux-gpu version`.
func FormatVersionString() string {
	return fmt.Sprintf(
		"pulse-linux-gpu %s (%s/%s, %s, Wire 0x06 + NVENC v12 4:4:4 + VAAPI DRM_PRIME_2 + PipeWire DMA-BUF)",
		PulseLinuxVersion,
		runtime.GOOS,
		runtime.GOARCH,
		runtime.Version(),
	)
}

// PCI vendor IDs commonly seen on Linux DRM render nodes.
func drmVendorName(vendorID string) string {
	switch strings.ToLower(strings.TrimSpace(vendorID)) {
	case "0x8086":
		return "Intel"
	case "0x1002":
		return "AMD"
	case "0x10de":
		return "NVIDIA"
	case "0x1af4":
		return "VirtIO"
	case "0x1414":
		return "Microsoft"
	default:
		if vendorID == "" {
			return "unknown"
		}
		return vendorID
	}
}

// DiscoverDRMRenderNodesFromFS enumerates renderD* nodes under devDRIDir and enriches them
// with PCI vendor/device/driver metadata from sysClassDRM (e.g. /sys/class/drm).
func DiscoverDRMRenderNodesFromFS(devDRIDir, sysClassDRM string) []DRMRenderNodeInfo {
	entries, err := os.ReadDir(devDRIDir)
	if err != nil {
		return []DRMRenderNodeInfo{}
	}

	nodes := []DRMRenderNodeInfo{}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "renderD") {
			continue
		}
		idxStr := strings.TrimPrefix(name, "renderD")
		idx, err := strconv.Atoi(idxStr)
		if err != nil {
			continue
		}

		fullPath := filepath.Join(devDRIDir, name)
		readable := false
		if f, openErr := os.Open(fullPath); openErr == nil {
			readable = true
			_ = f.Close()
		}

		node := DRMRenderNodeInfo{
			Path:      fullPath,
			Name:      name,
			NodeIndex: idx,
			Readable:  readable,
		}
		if sysClassDRM != "" {
			devDir := filepath.Join(sysClassDRM, name, "device")
			node.VendorID = readTrimmedFile(filepath.Join(devDir, "vendor"))
			node.DeviceID = readTrimmedFile(filepath.Join(devDir, "device"))
			node.Vendor = drmVendorName(node.VendorID)
			if drvLink, linkErr := os.Readlink(filepath.Join(devDir, "driver")); linkErr == nil {
				node.Driver = filepath.Base(drvLink)
			} else if uevent := readTrimmedFile(filepath.Join(devDir, "uevent")); uevent != "" {
				node.Driver = parseUeventDriver(uevent)
			}
		}
		nodes = append(nodes, node)
	}

	sort.Slice(nodes, func(i, j int) bool {
		return nodes[i].NodeIndex < nodes[j].NodeIndex
	})
	return nodes
}

func readTrimmedFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func parseUeventDriver(uevent string) string {
	for _, line := range strings.Split(uevent, "\n") {
		if strings.HasPrefix(line, "DRIVER=") {
			return strings.TrimSpace(strings.TrimPrefix(line, "DRIVER="))
		}
	}
	return ""
}

// SelectBestPipeline picks the optimal capture + encoder + codec + chroma combination
// from a GPUCapabilities probe report.
func SelectBestPipeline(caps *GPUCapabilities) {
	if caps == nil {
		return
	}

	caps.PreferredCapture = "none"
	for _, c := range caps.CaptureBackends {
		if c.Available && c.ZeroCopy {
			caps.PreferredCapture = c.Name
			break
		}
	}
	if caps.PreferredCapture == "none" {
		for _, c := range caps.CaptureBackends {
			if c.Available {
				caps.PreferredCapture = c.Name
				break
			}
		}
	}

	caps.PreferredEncoder = "libx264-444"
	caps.RecommendedCodec = CodecTypeH264
	caps.RecommendedChroma = Chroma444
	caps.ZeroCopyReady = false

	hasZeroCopyCapture := false
	for _, c := range caps.CaptureBackends {
		if c.Name == caps.PreferredCapture && c.Available && c.ZeroCopy {
			hasZeroCopyCapture = true
			break
		}
	}

	for _, enc := range caps.EncoderBackends {
		if !enc.Available || !enc.Hardware {
			continue
		}
		caps.PreferredEncoder = enc.Name
		if enc.SupportsHEVC444 {
			caps.RecommendedCodec = CodecTypeHEVC
			caps.RecommendedChroma = Chroma444
		} else if enc.SupportsH264444 {
			caps.RecommendedCodec = CodecTypeH264
			caps.RecommendedChroma = Chroma444
		} else if enc.SupportsHEVC {
			caps.RecommendedCodec = CodecTypeHEVC
			caps.RecommendedChroma = Chroma420
		} else {
			caps.RecommendedCodec = CodecTypeH264
			caps.RecommendedChroma = Chroma420
		}
		caps.ZeroCopyReady = hasZeroCopyCapture && enc.ZeroCopyDMABuf
		break
	}

	if caps.ZeroCopyReady {
		caps.Summary = fmt.Sprintf(
			"ZERO-COPY READY (%s -> %s, %s %s, target <2%% host CPU)",
			caps.PreferredCapture,
			caps.PreferredEncoder,
			caps.RecommendedCodec,
			caps.RecommendedChroma,
		)
		return
	}
	if caps.PreferredEncoder != "libx264-444" {
		caps.Summary = fmt.Sprintf(
			"HW ENCODE READY (%s -> %s, %s %s; host-memory upload)",
			caps.PreferredCapture,
			caps.PreferredEncoder,
			caps.RecommendedCodec,
			caps.RecommendedChroma,
		)
		return
	}
	caps.Summary = fmt.Sprintf(
		"SOFTWARE FALLBACK (capture=%s, encoder=%s; no Linux GPU encoder detected on %s/%s)",
		caps.PreferredCapture,
		caps.PreferredEncoder,
		caps.OS,
		caps.Arch,
	)
}

// FormatCapabilitiesTable formats a GPUCapabilities report as a crisp terminal table for `doctor`.
func FormatCapabilitiesTable(caps GPUCapabilities) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Pulse Linux GPU Doctor — %s (%s/%s, %s)\n", caps.Version, caps.OS, caps.Arch, caps.GoVersion)
	fmt.Fprintf(&b, "Session: %s | Preferred: capture=%s encoder=%s (%s %s)\n",
		caps.SessionType,
		caps.PreferredCapture,
		caps.PreferredEncoder,
		caps.RecommendedCodec,
		caps.RecommendedChroma,
	)
	b.WriteString(strings.Repeat("-", 88) + "\n")
	b.WriteString("CAPTURE BACKENDS\n")
	for _, c := range caps.CaptureBackends {
		status := "MISS"
		if c.Available {
			status = "PASS"
		}
		zc := "cpu"
		if c.ZeroCopy {
			zc = "dmabuf"
		}
		fmt.Fprintf(&b, "  [%-4s] %-18s (%-6s)  %s\n", status, c.Name, zc, c.Detail)
	}

	b.WriteString("\nENCODER BACKENDS\n")
	for _, e := range caps.EncoderBackends {
		status := "MISS"
		if e.Available {
			if e.Hardware {
				status = "PASS"
			} else {
				status = "FALL"
			}
		}
		profileCaps := formatEncoderProfileCaps(e)
		fmt.Fprintf(&b, "  [%-4s] %-14s %-22s  %s\n", status, e.Name, profileCaps, e.Detail)
	}

	if len(caps.DRMRenderNodes) > 0 {
		b.WriteString("\nDRM RENDER NODES\n")
		for _, n := range caps.DRMRenderNodes {
			access := "no-access"
			if n.Readable {
				access = "rw/ok"
			}
			fmt.Fprintf(&b, "  %-22s driver=%-10s vendor=%-8s dev=%-6s (%s)\n",
				n.Path,
				nonEmptyOr(n.Driver, "unknown"),
				nonEmptyOr(n.Vendor, "unknown"),
				nonEmptyOr(n.DeviceID, "n/a"),
				access,
			)
		}
	}

	b.WriteString(strings.Repeat("-", 88) + "\n")
	fmt.Fprintf(&b, "Summary: %s\n", caps.Summary)
	return b.String()
}

func formatEncoderProfileCaps(e EncoderBackendInfo) string {
	parts := []string{}
	if e.SupportsH264444 {
		parts = append(parts, "H264:444")
	} else if e.SupportsH264 {
		parts = append(parts, "H264:420")
	}
	if e.SupportsHEVC444 {
		parts = append(parts, "HEVC:444")
	} else if e.SupportsHEVC {
		parts = append(parts, "HEVC:420")
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}

func nonEmptyOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
