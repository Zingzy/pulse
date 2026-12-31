package gpu

import (
	"bytes"
	"errors"
	"runtime"
	"testing"
)

func TestNVENCv12ExactGUIDBytesAndStructVersions(t *testing.T) {
	// Verify every GUID against official NVIDIA Video Codec SDK v12 nvEncodeAPI.h
	// including exact COM mixed-endian 16-byte ABI layout.
	cases := []struct {
		name       string
		guid       NVENCGUID
		wantString string
		wantBytes  [16]byte
	}{
		{
			name:       "NV_ENC_CODEC_H264_GUID",
			guid:       NVENCCodecH264GUID,
			wantString: "{6BC82762-4E63-4CA4-AA85-1E50F321F6BF}",
			wantBytes: [16]byte{
				0x62, 0x27, 0xc8, 0x6b, 0x63, 0x4e, 0xa4, 0x4c,
				0xaa, 0x85, 0x1e, 0x50, 0xf3, 0x21, 0xf6, 0xbf,
			},
		},
		{
			name:       "NV_ENC_CODEC_HEVC_GUID",
			guid:       NVENCCodecHEVCGUID,
			wantString: "{790CDC88-4522-4D7B-9425-BDA9975F7603}",
			wantBytes: [16]byte{
				0x88, 0xdc, 0x0c, 0x79, 0x22, 0x45, 0x7b, 0x4d,
				0x94, 0x25, 0xbd, 0xa9, 0x97, 0x5f, 0x76, 0x03,
			},
		},
		{
			name:       "NV_ENC_H264_PROFILE_HIGH_GUID",
			guid:       NVENCH264ProfileHighGUID,
			wantString: "{E7CBC309-4F7A-4B89-AF2A-D537C92BE310}",
			wantBytes: [16]byte{
				0x09, 0xc3, 0xcb, 0xe7, 0x7a, 0x4f, 0x89, 0x4b,
				0xaf, 0x2a, 0xd5, 0x37, 0xc9, 0x2b, 0xe3, 0x10,
			},
		},
		{
			name:       "NV_ENC_H264_PROFILE_HIGH_444_GUID",
			guid:       NVENCH264ProfileHigh444GUID,
			wantString: "{7AC663CB-A598-4960-B844-339B261A7D52}",
			wantBytes: [16]byte{
				0xcb, 0x63, 0xc6, 0x7a, 0x98, 0xa5, 0x60, 0x49,
				0xb8, 0x44, 0x33, 0x9b, 0x26, 0x1a, 0x7d, 0x52,
			},
		},
		{
			name:       "NV_ENC_HEVC_PROFILE_MAIN_GUID",
			guid:       NVENCHEVCProfileMainGUID,
			wantString: "{B514C39A-B55B-40FA-878F-F1253B4DFDEC}",
			wantBytes: [16]byte{
				0x9a, 0xc3, 0x14, 0xb5, 0x5b, 0xb5, 0xfa, 0x40,
				0x87, 0x8f, 0xf1, 0x25, 0x3b, 0x4d, 0xfd, 0xec,
			},
		},
		{
			name:       "NV_ENC_HEVC_PROFILE_FREXT_GUID",
			guid:       NVENCHEVCProfileFRExtGUID,
			wantString: "{51EC32B5-1B4C-453C-9CBD-B616BD621341}",
			wantBytes: [16]byte{
				0xb5, 0x32, 0xec, 0x51, 0x4c, 0x1b, 0x3c, 0x45,
				0x9c, 0xbd, 0xb6, 0x16, 0xbd, 0x62, 0x13, 0x41,
			},
		},
		{
			name:       "NV_ENC_PRESET_P1_GUID",
			guid:       NVENCPresetP1GUID,
			wantString: "{FC0A8D3E-45F8-4CF8-80C7-298871590EBF}",
			wantBytes: [16]byte{
				0x3e, 0x8d, 0x0a, 0xfc, 0xf8, 0x45, 0xf8, 0x4c,
				0x80, 0xc7, 0x29, 0x88, 0x71, 0x59, 0x0e, 0xbf,
			},
		},
	}

	for _, tc := range cases {
		if got := tc.guid.String(); got != tc.wantString {
			t.Fatalf("%s String() = %s, want %s", tc.name, got, tc.wantString)
		}
		if got := tc.guid.Bytes(); got != tc.wantBytes {
			t.Fatalf("%s Bytes() = %x, want %x", tc.name, got, tc.wantBytes)
		}
	}

	// Verify NVENCAPI_STRUCT_VERSION(ver) bit packing for SDK 12.2:
	// 0x70000000 | (minor=2 << 24) | (ver << 16) | major=12(0x0C)
	if got := NVENCStructVersion(2); got != 0x7202000C {
		t.Fatalf("NVENCStructVersion(2) = 0x%08x, want 0x7202000C", got)
	}
	if got := NVENCStructVersion(7); got != 0x7207000C {
		t.Fatalf("NVENCStructVersion(7) = 0x%08x, want 0x7207000C", got)
	}
}

func TestNVENCProfilePlanUltraLowLatency444And420(t *testing.T) {
	// H.264 High 4:4:4 Predictive plan
	planH264, err := BuildNVENCProfilePlan(EncoderConfig{
		Width:          2560,
		Height:         1440,
		FPS:            60,
		Codec:          CodecTypeH264,
		Chroma:         Chroma444,
		BitrateKbps:    12000,
		MaxBitrateKbps: 16000,
		LowLatency:     true,
		ZeroCopyDMABuf: true,
	})
	if err != nil {
		t.Fatalf("BuildNVENCProfilePlan(H264 444) error: %v", err)
	}
	if planH264.CodecGUID != NVENCCodecH264GUID {
		t.Fatalf("codec GUID mismatch")
	}
	if planH264.ProfileGUID != NVENCH264ProfileHigh444GUID {
		t.Fatalf("expected H.264 High 4:4:4 GUID, got %s", planH264.ProfileGUID)
	}
	if planH264.PresetGUID != NVENCPresetP1GUID || planH264.TuningInfo != NVENCTuningUltraLowLatency {
		t.Fatalf("expected P1 + ULTRA_LOW_LATENCY, got preset=%s tuning=%d", planH264.PresetGUID, planH264.TuningInfo)
	}
	if planH264.FrameIntervalP != 1 || !planH264.EnableIntraRefresh || !planH264.RepeatSPSPPS || !planH264.ZeroReorderDelay {
		t.Fatalf("low-latency NVENC invariants violated: %+v", planH264)
	}
	if planH264.GOPLength != NVENCInfiniteGOPLength || planH264.ChromaFormatIDC != 3 {
		t.Fatalf("expected infinite GOP + chromaFormatIDC=3, got gop=%#x chroma=%d", planH264.GOPLength, planH264.ChromaFormatIDC)
	}
	if planH264.VBVBufferSizeBits != 200000 {
		t.Fatalf("expected 1-frame VBV (12Mbps/60fps = 200000 bits), got %d", planH264.VBVBufferSizeBits)
	}

	// HEVC Main 4:4:4 (FRExt) plan
	planHEVC, err := BuildNVENCProfilePlan(EncoderConfig{
		Width:       3840,
		Height:      2160,
		FPS:         60,
		Codec:       CodecTypeHEVC,
		Chroma:      Chroma444,
		BitrateKbps: 18000,
	})
	if err != nil {
		t.Fatalf("BuildNVENCProfilePlan(HEVC 444) error: %v", err)
	}
	if planHEVC.CodecGUID != NVENCCodecHEVCGUID || planHEVC.ProfileGUID != NVENCHEVCProfileFRExtGUID {
		t.Fatalf("expected HEVC FRExt 4:4:4 GUIDs, got codec=%s profile=%s", planHEVC.CodecGUID, planHEVC.ProfileGUID)
	}
	if planHEVC.ChromaFormatIDC != 3 {
		t.Fatalf("expected chromaFormatIDC=3 for HEVC 444, got %d", planHEVC.ChromaFormatIDC)
	}

	// Standard 4:2:0 profiles
	planH264420, err := BuildNVENCProfilePlan(EncoderConfig{Width: 1920, Height: 1080, Codec: CodecTypeH264, Chroma: Chroma420})
	if err != nil || planH264420.ProfileGUID != NVENCH264ProfileHighGUID || planH264420.ChromaFormatIDC != 1 {
		t.Fatalf("unexpected H.264 4:2:0 plan: %+v err=%v", planH264420, err)
	}
	planHEVC420, err := BuildNVENCProfilePlan(EncoderConfig{Width: 1920, Height: 1080, Codec: CodecTypeHEVC, Chroma: Chroma420})
	if err != nil || planHEVC420.ProfileGUID != NVENCHEVCProfileMainGUID || planHEVC420.ChromaFormatIDC != 1 {
		t.Fatalf("unexpected HEVC 4:2:0 plan: %+v err=%v", planHEVC420, err)
	}

	// Buffer format mapping checks (host BGRA / NV12 / YUV444)
	if got := NVENCBufferFormatForPixelFormat(PixelFormatBGRA, Chroma444); got != NVENCBufferFormatARGB {
		t.Fatalf("BGRA map = %#x, want ARGB", got)
	}
	if got := NVENCBufferFormatForPixelFormat(PixelFormatNV12, Chroma420); got != NVENCBufferFormatNV12 {
		t.Fatalf("NV12 map = %#x, want NV12", got)
	}
	if got := NVENCBufferFormatForPixelFormat(PixelFormatYUV444, Chroma444); got != NVENCBufferFormatYUV444 {
		t.Fatalf("YUV444 map = %#x, want YUV444", got)
	}

	// Reject invalid dimensions.
	if _, err := BuildNVENCProfilePlan(EncoderConfig{Width: 0, Height: 1080}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for zero width, got %v", err)
	}
}

func TestNVENCAnnexBSPSPPSExtractionAnd0x06Framing(t *testing.T) {
	// Test H.264 High 4:4:4 Predictive Annex-B SPS/PPS extraction & 0x06 packet framing.
	auH264 := BuildSyntheticAnnexBKeyframe(CodecTypeH264, Chroma444, 1920, 1080, 120)
	ps := ExtractAnnexBParamSets(auH264, CodecTypeH264)
	if len(ps.SPS) == 0 || len(ps.PPS) == 0 || !ps.HasIDR {
		t.Fatalf("missing H.264 SPS/PPS/IDR: %+v", ps)
	}
	if ps.H264ProfileIDC != H264Profile444 || ps.H264LevelIDC != 0x33 || ps.ChromaFormatIDC != 3 {
		t.Fatalf("expected H.264 profile_idc=244 level=0x33 chroma=3, got %+v", ps)
	}

	frame := &CapturedFrame{Width: 1920, Height: 1080, PtsUs: 1234567, GrabUs: 22, ConvertUs: 0}
	enc := &EncodedFrame{Data: auH264, IsKeyframe: true, Is444: true, IsHEVC: false, EncodeUs: 380, EffectiveCRF: 18.0}
	pkt, err := EncodeFramePacket(3, 1, frame, enc)
	if err != nil {
		t.Fatalf("EncodeFramePacket error: %v", err)
	}
	hdr, payload, err := DecodeV8Header(pkt)
	if err != nil {
		t.Fatalf("DecodeV8Header error: %v", err)
	}
	if hdr.Flags != (FlagIsKey | FlagIs444) {
		t.Fatalf("H.264 444 keyframe flags = 0x%02x, want 0x%02x", hdr.Flags, FlagIsKey|FlagIs444)
	}
	if !bytes.Equal(payload, auH264) {
		t.Fatalf("0x06 payload corrupted")
	}

	// Test HEVC Main 4:4:4 (RExt) VPS/SPS/PPS extraction & 0x06 packet framing.
	auHEVC := BuildSyntheticAnnexBKeyframe(CodecTypeHEVC, Chroma444, 3840, 2160, 60)
	psHEVC := ExtractAnnexBParamSets(auHEVC, CodecTypeHEVC)
	if len(psHEVC.VPS) == 0 || len(psHEVC.SPS) == 0 || len(psHEVC.PPS) == 0 || !psHEVC.HasIDR {
		t.Fatalf("missing HEVC VPS/SPS/PPS/IDR: %+v", psHEVC)
	}
	if psHEVC.HEVCProfileIDC != 4 || psHEVC.ChromaFormatIDC != 3 {
		t.Fatalf("expected HEVC RExt profile=4 chroma=3, got %+v", psHEVC)
	}

	encHEVC := &EncodedFrame{Data: auHEVC, IsKeyframe: true, Is444: true, IsHEVC: true, EncodeUs: 410, EffectiveCRF: 16.0}
	pktHEVC, err := EncodeFramePacket(3, 2, &CapturedFrame{Width: 3840, Height: 2160, PtsUs: 2000000}, encHEVC)
	if err != nil {
		t.Fatalf("EncodeFramePacket(HEVC) error: %v", err)
	}
	hdrHEVC, _, err := DecodeV8Header(pktHEVC)
	if err != nil {
		t.Fatalf("DecodeV8Header(HEVC) error: %v", err)
	}
	wantHEVCFlags := FlagIsKey | FlagIs444 | FlagIsHEVC
	if hdrHEVC.Flags != wantHEVCFlags {
		t.Fatalf("HEVC 444 keyframe flags = 0x%02x, want 0x%02x", hdrHEVC.Flags, wantHEVCFlags)
	}
}

func TestNVENCStubOnNonLinux(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("stub check targets non-Linux builds")
	}
	_, err := NewNVENCEncoder(EncoderConfig{Width: 1920, Height: 1080, Codec: CodecTypeHEVC, Chroma: Chroma444})
	if !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("expected ErrBackendUnavailable on %s, got %v", runtime.GOOS, err)
	}
}
