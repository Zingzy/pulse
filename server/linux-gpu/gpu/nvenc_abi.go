package gpu

import (
	"encoding/binary"
	"fmt"
)

// NVENC Video Codec SDK v12.2 ABI version constants (zero SDK headers required).
const (
	NVENCAPIMajorVersion uint32 = 12
	NVENCAPIMinorVersion uint32 = 2
	NVENCAPIVersion      uint32 = NVENCAPIMajorVersion | (NVENCAPIMinorVersion << 24)

	NVENCInfiniteGOPLength uint32 = 0xFFFFFFFF

	// NV_ENC_TUNING_INFO values (nvEncodeAPI.h v12).
	NVENCTuningUndefined       uint32 = 0
	NVENCTuningHighQuality     uint32 = 1
	NVENCTuningLowLatency      uint32 = 2
	NVENCTuningUltraLowLatency uint32 = 3
	NVENCTuningLossless        uint32 = 4

	// NV_ENC_PARAMS_RC_MODE values.
	NVENCRateControlConstQP uint32 = 0x00
	NVENCRateControlVBR     uint32 = 0x01
	NVENCRateControlCBR     uint32 = 0x02

	// NV_ENC_BUFFER_FORMAT values.
	NVENCBufferFormatNV12   uint32 = 0x00000001
	NVENCBufferFormatYUV444 uint32 = 0x00001000
	NVENCBufferFormatARGB   uint32 = 0x01000000 // Little-endian BGRA byte order [B,G,R,A].
	NVENCBufferFormatABGR   uint32 = 0x10000000

	// NV_ENC_INPUT_RESOURCE_TYPE values.
	NVENCInputResourceCUDADevicePtr uint32 = 0x01
	NVENCInputResourceCUDAArray     uint32 = 0x02
)

// NVENCStructVersion mirrors NVENCAPI_STRUCT_VERSION(ver) from NVIDIA nvEncodeAPI.h v12.
func NVENCStructVersion(ver uint32) uint32 {
	return NVENCAPIVersion | ((ver & 0xFF) << 16) | (0x7 << 28)
}

// NVENCGUID represents the 16-byte COM/Windows mixed-endian GUID expected by libnvidia-encode.so.1.
type NVENCGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// Bytes returns the exact 16-byte little-endian-header / big-endian-tail ABI representation.
func (g NVENCGUID) Bytes() [16]byte {
	var out [16]byte
	binary.LittleEndian.PutUint32(out[0:4], g.Data1)
	binary.LittleEndian.PutUint16(out[4:6], g.Data2)
	binary.LittleEndian.PutUint16(out[6:8], g.Data3)
	copy(out[8:16], g.Data4[:])
	return out
}

// String formats the GUID in canonical {XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX} notation.
func (g NVENCGUID) String() string {
	return fmt.Sprintf(
		"{%08X-%04X-%04X-%02X%02X-%02X%02X%02X%02X%02X%02X}",
		g.Data1,
		g.Data2,
		g.Data3,
		g.Data4[0], g.Data4[1],
		g.Data4[2], g.Data4[3], g.Data4[4], g.Data4[5], g.Data4[6], g.Data4[7],
	)
}

// Official NVIDIA Video Codec SDK v12 GUID constants (verified byte-for-byte against nvEncodeAPI.h).
var (
	NVENCCodecH264GUID = NVENCGUID{
		Data1: 0x6bc82762,
		Data2: 0x4e63,
		Data3: 0x4ca4,
		Data4: [8]byte{0xaa, 0x85, 0x1e, 0x50, 0xf3, 0x21, 0xf6, 0xbf},
	}
	NVENCCodecHEVCGUID = NVENCGUID{
		Data1: 0x790cdc88,
		Data2: 0x4522,
		Data3: 0x4d7b,
		Data4: [8]byte{0x94, 0x25, 0xbd, 0xa9, 0x97, 0x5f, 0x76, 0x03},
	}
	NVENCH264ProfileHighGUID = NVENCGUID{
		Data1: 0xe7cbc309,
		Data2: 0x4f7a,
		Data3: 0x4b89,
		Data4: [8]byte{0xaf, 0x2a, 0xd5, 0x37, 0xc9, 0x2b, 0xe3, 0x10},
	}
	NVENCH264ProfileHigh444GUID = NVENCGUID{
		Data1: 0x7ac663cb,
		Data2: 0xa598,
		Data3: 0x4960,
		Data4: [8]byte{0xb8, 0x44, 0x33, 0x9b, 0x26, 0x1a, 0x7d, 0x52},
	}
	NVENCHEVCProfileMainGUID = NVENCGUID{
		Data1: 0xb514c39a,
		Data2: 0xb55b,
		Data3: 0x40fa,
		Data4: [8]byte{0x87, 0x8f, 0xf1, 0x25, 0x3b, 0x4d, 0xfd, 0xec},
	}
	NVENCHEVCProfileFRExtGUID = NVENCGUID{
		Data1: 0x51ec32b5,
		Data2: 0x1b4c,
		Data3: 0x453c,
		Data4: [8]byte{0x9c, 0xbd, 0xb6, 0x16, 0xbd, 0x62, 0x13, 0x41},
	}
	NVENCPresetP1GUID = NVENCGUID{
		Data1: 0xfc0a8d3e,
		Data2: 0x45f8,
		Data3: 0x4cf8,
		Data4: [8]byte{0x80, 0xc7, 0x29, 0x88, 0x71, 0x59, 0x0e, 0xbf},
	}
)

// NVENCProfilePlan captures the exact validated NVENC v12 session configuration derived
// from EncoderConfig before crossing into libnvidia-encode.so.1.
type NVENCProfilePlan struct {
	CodecGUID          NVENCGUID
	ProfileGUID        NVENCGUID
	PresetGUID         NVENCGUID
	TuningInfo         uint32
	BufferFormat       uint32
	ChromaFormatIDC    uint32
	FrameIntervalP     int32
	GOPLength          uint32
	EnableIntraRefresh bool
	IntraRefreshPeriod uint32
	IntraRefreshCount  uint32
	RepeatSPSPPS       bool
	ZeroReorderDelay   bool
	RateControlMode    uint32
	AverageBitrateBps  uint32
	MaxBitrateBps      uint32
	VBVBufferSizeBits  uint32
	ZeroCopyDMABuf     bool
	Width              uint32
	Height             uint32
	FPS                uint32
}

// NVENCBufferFormatForPixelFormat maps a Pulse PixelFormat + ChromaMode to an NVENC buffer format.
func NVENCBufferFormatForPixelFormat(pf PixelFormat, chroma ChromaMode) uint32 {
	switch pf {
	case PixelFormatNV12:
		return NVENCBufferFormatNV12
	case PixelFormatYUV444:
		return NVENCBufferFormatYUV444
	case PixelFormatABGR8888:
		return NVENCBufferFormatABGR
	case PixelFormatBGRA, PixelFormatXRGB8888:
		return NVENCBufferFormatARGB
	default:
		if chroma == Chroma444 {
			return NVENCBufferFormatARGB
		}
		return NVENCBufferFormatNV12
	}
}

// BuildNVENCProfilePlan builds and validates the ultra-low-latency NVENC v12 plan
// (P1 + ULTRA_LOW_LATENCY, frameIntervalP=1, rolling intra-refresh, repeatSPSPPS=1, zeroReorderDelay=1).
func BuildNVENCProfilePlan(cfg EncoderConfig) (NVENCProfilePlan, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return NVENCProfilePlan{}, err
	}

	plan := NVENCProfilePlan{
		PresetGUID:         NVENCPresetP1GUID,
		TuningInfo:         NVENCTuningUltraLowLatency,
		FrameIntervalP:     1,
		GOPLength:          NVENCInfiniteGOPLength,
		EnableIntraRefresh: true,
		IntraRefreshPeriod: uint32(norm.IntraRefreshPeriod),
		IntraRefreshCount:  uint32(norm.IntraRefreshCount),
		RepeatSPSPPS:       true,
		ZeroReorderDelay:   true,
		RateControlMode:    NVENCRateControlCBR,
		AverageBitrateBps:  uint32(norm.BitrateKbps) * 1000,
		MaxBitrateBps:      uint32(norm.MaxBitrateKbps) * 1000,
		VBVBufferSizeBits:  uint32(norm.BitrateKbps) * 1000 / uint32(norm.FPS),
		ZeroCopyDMABuf:     norm.ZeroCopyDMABuf,
		Width:              uint32(norm.Width),
		Height:             uint32(norm.Height),
		FPS:                uint32(norm.FPS),
	}

	if norm.Chroma == Chroma444 {
		plan.ChromaFormatIDC = 3
		plan.BufferFormat = NVENCBufferFormatARGB
	} else {
		plan.ChromaFormatIDC = 1
		plan.BufferFormat = NVENCBufferFormatNV12
	}

	switch norm.Codec {
	case CodecTypeH264:
		plan.CodecGUID = NVENCCodecH264GUID
		if norm.Chroma == Chroma444 {
			plan.ProfileGUID = NVENCH264ProfileHigh444GUID
		} else {
			plan.ProfileGUID = NVENCH264ProfileHighGUID
		}
	case CodecTypeHEVC:
		plan.CodecGUID = NVENCCodecHEVCGUID
		if norm.Chroma == Chroma444 {
			plan.ProfileGUID = NVENCHEVCProfileFRExtGUID
		} else {
			plan.ProfileGUID = NVENCHEVCProfileMainGUID
		}
	}

	return plan, nil
}
