package gpu

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestVAAPIDRMRenderNodeEnumeration(t *testing.T) {
	tmp := t.TempDir()
	devDRI := filepath.Join(tmp, "dev", "dri")
	sysDRM := filepath.Join(tmp, "sys", "class", "drm")

	if err := os.MkdirAll(devDRI, 0o755); err != nil {
		t.Fatal(err)
	}
	// Create synthetic renderD129 (AMD) and renderD128 (Intel) plus non-render card0 to verify sort & filter.
	for _, name := range []string{"card0", "renderD129", "renderD128", "controlD64"} {
		if err := os.WriteFile(filepath.Join(devDRI, name), []byte{}, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Populate sysfs metadata for renderD128 (Intel i915) and renderD129 (AMD amdgpu).
	intelDev := filepath.Join(sysDRM, "renderD128", "device")
	amdDev := filepath.Join(sysDRM, "renderD129", "device")
	if err := os.MkdirAll(intelDev, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(amdDev, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(intelDev, "vendor"), []byte("0x8086\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(intelDev, "device"), []byte("0x9a49\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(intelDev, "uevent"), []byte("DRIVER=i915\nPCI_CLASS=30000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(amdDev, "vendor"), []byte("0x1002\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(amdDev, "device"), []byte("0x744c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(amdDev, "uevent"), []byte("DRIVER=amdgpu\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	nodes := DiscoverDRMRenderNodesFromFS(devDRI, sysDRM)
	if len(nodes) != 2 {
		t.Fatalf("expected 2 render nodes, got %d: %+v", len(nodes), nodes)
	}
	if nodes[0].Name != "renderD128" || nodes[0].Vendor != "Intel" || nodes[0].Driver != "i915" || !nodes[0].Readable {
		t.Fatalf("unexpected renderD128 info: %+v", nodes[0])
	}
	if nodes[1].Name != "renderD129" || nodes[1].Vendor != "AMD" || nodes[1].Driver != "amdgpu" || !nodes[1].Readable {
		t.Fatalf("unexpected renderD129 info: %+v", nodes[1])
	}
}

func TestVAAPIDRMPrime2DescriptorPacking(t *testing.T) {
	// Case 1: Dual-plane NV12 sharing ONE GEM object fd (typical PipeWire/Mesa export) with tiling modifier.
	const intelYTiled uint64 = 0x0100000000000002
	nv12 := &DMABufDescriptor{
		Width:     1920,
		Height:    1080,
		DRMFourCC: DRMFormatNV12,
		Modifier:  intelYTiled,
		Planes: []DMABufPlane{
			{FD: 17, Offset: 0, Stride: 1920, Size: 1920 * 1080, Modifier: intelYTiled},
			{FD: 17, Offset: 1920 * 1080, Stride: 1920, Size: 1920 * 540, Modifier: intelYTiled},
		},
	}

	desc, err := PackDRMPrime2Descriptor(nv12)
	if err != nil {
		t.Fatalf("PackDRMPrime2Descriptor(NV12) error: %v", err)
	}
	if desc.FourCC != VAFourCCNV12 || desc.Width != 1920 || desc.Height != 1080 {
		t.Fatalf("unexpected descriptor header: %+v", desc)
	}
	if desc.NumObjects != 1 {
		t.Fatalf("expected deduplicated NumObjects=1 for shared fd, got %d", desc.NumObjects)
	}
	if desc.Objects[0].FD != 17 || desc.Objects[0].DRMFormatModifier != intelYTiled {
		t.Fatalf("unexpected object[0]: %+v", desc.Objects[0])
	}
	wantTotalSize := uint32(1920*1080 + 1920*540)
	if desc.Objects[0].Size != wantTotalSize {
		t.Fatalf("deduplicated object size = %d, want %d", desc.Objects[0].Size, wantTotalSize)
	}
	if desc.NumLayers != 1 || desc.Layers[0].NumPlanes != 2 {
		t.Fatalf("unexpected layers: %+v", desc.Layers[0])
	}
	if desc.Layers[0].ObjectIndex[0] != 0 || desc.Layers[0].ObjectIndex[1] != 0 ||
		desc.Layers[0].Offset[1] != 1920*1080 || desc.Layers[0].Pitch[1] != 1920 {
		t.Fatalf("unexpected plane mapping: %+v", desc.Layers[0])
	}

	// Case 2: Disjoint 3-plane YUV444 across 3 distinct DMA-BUF fds.
	yuv444 := &DMABufDescriptor{
		Width:     1280,
		Height:    720,
		DRMFourCC: DRMFormatYUV444,
		Modifier:  DRMFormatModLinear,
		Planes: []DMABufPlane{
			{FD: 21, Offset: 0, Stride: 1280},
			{FD: 22, Offset: 0, Stride: 1280},
			{FD: 23, Offset: 0, Stride: 1280},
		},
	}
	desc444, err := PackDRMPrime2Descriptor(yuv444)
	if err != nil {
		t.Fatalf("PackDRMPrime2Descriptor(YUV444) error: %v", err)
	}
	if desc444.FourCC != VAFourCC444P || desc444.NumObjects != 3 || desc444.Layers[0].NumPlanes != 3 {
		t.Fatalf("unexpected YUV444 descriptor: %+v", desc444)
	}
	if desc444.Layers[0].ObjectIndex[0] != 0 || desc444.Layers[0].ObjectIndex[1] != 1 || desc444.Layers[0].ObjectIndex[2] != 2 {
		t.Fatalf("unexpected disjoint object indices: %+v", desc444.Layers[0].ObjectIndex)
	}

	// Invalid negative fd rejected cleanly.
	if _, err := PackDRMPrime2Descriptor(&DMABufDescriptor{
		Width: 640, Height: 480, DRMFourCC: DRMFormatXRGB8888,
		Planes: []DMABufPlane{{FD: -1, Stride: 2560}},
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for negative fd, got %v", err)
	}
}

func TestVAAPIEntrypointSelectionAndLowDelayPlan(t *testing.T) {
	// Prefer EncSliceLP when available.
	ep, ok := SelectVAAPIEntrypoint([]int32{VAEntrypointEncSlice, VAEntrypointEncSliceLP}, true)
	if !ok || ep != VAEntrypointEncSliceLP {
		t.Fatalf("expected VAEntrypointEncSliceLP (%d), got %d ok=%v", VAEntrypointEncSliceLP, ep, ok)
	}
	// Fall back to EncSlice when LP absent.
	ep, ok = SelectVAAPIEntrypoint([]int32{VAEntrypointEncSlice}, true)
	if !ok || ep != VAEntrypointEncSlice {
		t.Fatalf("expected VAEntrypointEncSlice fallback, got %d ok=%v", ep, ok)
	}
	// Reject decode-only drivers.
	if _, ok := SelectVAAPIEntrypoint([]int32{1, 2}, true); ok {
		t.Fatalf("expected no encode entrypoint when driver only exposes VLD")
	}

	plan, err := BuildVAAPIEncodePlan(EncoderConfig{
		Width:          1920,
		Height:         1080,
		FPS:            60,
		Codec:          CodecTypeHEVC,
		Chroma:         Chroma444,
		BitrateKbps:    10000,
		PreferLowPower: true,
		ZeroCopyDMABuf: true,
	})
	if err != nil {
		t.Fatalf("BuildVAAPIEncodePlan error: %v", err)
	}
	if plan.Profile != VAProfileHEVCMain444 || plan.RTFormat != VARTFormatYUV444 || plan.IPPeriod != 1 {
		t.Fatalf("expected HEVC Main 444 + YUV444 + zero B-frames (IPPeriod=1), got %+v", plan)
	}
	if plan.DRMRenderNode != "/dev/dri/renderD128" {
		t.Fatalf("expected default renderD128 node, got %q", plan.DRMRenderNode)
	}

	// Verify VAAPI 0x06 emission with H.264 4:2:0 Annex-B payload.
	au := BuildSyntheticAnnexBKeyframe(CodecTypeH264, Chroma420, 1920, 1080, 60)
	pkt, err := EncodeFramePacket(
		9,
		15,
		&CapturedFrame{Width: 1920, Height: 1080, PtsUs: 555000, GrabUs: 19},
		&EncodedFrame{Data: au, IsKeyframe: true, Is444: false, IsHEVC: false, EncodeUs: 640, EffectiveCRF: 19.0},
	)
	if err != nil {
		t.Fatalf("EncodeFramePacket error: %v", err)
	}
	hdr, payload, err := DecodeV8Header(pkt)
	if err != nil {
		t.Fatalf("DecodeV8Header error: %v", err)
	}
	if hdr.Magic != WireMagicV8 || hdr.Flags != FlagIsKey || hdr.Epoch != 9 || hdr.FrameID != 15 {
		t.Fatalf("unexpected VAAPI 0x06 header: %+v", hdr)
	}
	ps := ExtractAnnexBParamSets(payload, CodecTypeH264)
	if ps.H264ProfileIDC != H264ProfileHigh || ps.ChromaFormatIDC != 1 || !ps.HasIDR {
		t.Fatalf("unexpected VAAPI H.264 4:2:0 SPS/IDR parse: %+v", ps)
	}
}

func TestVAAPIStubOnNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("stub check targets non-Linux builds")
	}
	_, err := NewVAAPIEncoder(EncoderConfig{Width: 1920, Height: 1080, Codec: CodecTypeH264, Chroma: Chroma420})
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("expected ErrBackendUnavailable on %s, got %v", runtime.GOOS, err)
	}
}
