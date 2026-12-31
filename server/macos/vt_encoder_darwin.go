//go:build darwin && cgo

package main

/*
#cgo darwin CFLAGS: -O3
#cgo darwin LDFLAGS: -framework VideoToolbox -framework CoreMedia -framework CoreVideo -framework CoreFoundation -framework Foundation -framework IOSurface -framework Metal -framework ScreenCaptureKit -framework CoreGraphics -framework ApplicationServices
#include "vt_encoder_darwin.h"
#include "metal_prep_darwin.h"
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// VTChroma444Probe reports the real OSStatus and SPS bitstream verification of hardware 4:4:4 support.
type VTChroma444Probe struct {
	Codec          FrameCodec
	CreateStatus   int32
	ProfileStatus  int32
	MaxDelayStatus int32
	PrepareStatus  int32
	EncodeStatus   int32
	UsingHardware  bool
	SPSProfileIDC  int32
	SPSChromaIDC   int32 // 3 = 4:4:4, 2 = 4:2:2, 1 = 4:2:0
	EncoderID      string
}

// ProbeVTChroma444 runs a live Apple Silicon VideoToolbox hardware 4:4:4 probe and verifies
// the emitted SPS chroma_format_idc directly from the encoded bitstream.
func ProbeVTChroma444(codec FrameCodec) VTChroma444Probe {
	cCodec := C.int32_t(C.VT_CODEC_H264)
	if codec == CodecTypeHEVC {
		cCodec = C.int32_t(C.VT_CODEC_HEVC)
	}
	var raw C.VTChroma444ProbeResult
	C.vt_probe_chroma444(cCodec, &raw)
	return decodeVTChroma444Probe(codec, &raw)
}

// ProbeVTChroma444PixelFormat probes hardware 4:4:4 encoding with an explicit CoreVideo FourCC
// pixel format (e.g., '444f', '444v', 'BGRA', 'v308', 'y416').
func ProbeVTChroma444PixelFormat(codec FrameCodec, fourcc uint32) VTChroma444Probe {
	cCodec := C.int32_t(C.VT_CODEC_H264)
	if codec == CodecTypeHEVC {
		cCodec = C.int32_t(C.VT_CODEC_HEVC)
	}
	var raw C.VTChroma444ProbeResult
	C.vt_probe_chroma444_fmt(cCodec, C.uint32_t(fourcc), &raw)
	return decodeVTChroma444Probe(codec, &raw)
}

func decodeVTChroma444Probe(codec FrameCodec, raw *C.VTChroma444ProbeResult) VTChroma444Probe {
	return VTChroma444Probe{
		Codec:          codec,
		CreateStatus:   int32(raw.create_status),
		ProfileStatus:  int32(raw.profile_status),
		MaxDelayStatus: int32(raw.max_delay_status),
		PrepareStatus:  int32(raw.prepare_status),
		EncodeStatus:   int32(raw.encode_status),
		UsingHardware:  raw.using_hw != 0,
		SPSProfileIDC:  int32(raw.sps_profile_idc),
		SPSChromaIDC:   int32(raw.sps_chroma_idc),
		EncoderID:      C.GoString(&raw.encoder_id[0]),
	}
}

// MetalPrepAvailable reports whether Apple Silicon Metal GPU compute prep is available.
func MetalPrepAvailable() bool {
	return C.metal_prep_available() != 0
}

// MetalDeviceName returns the active Metal GPU device name (e.g. "Apple M5").
func MetalDeviceName() string {
	return C.GoString(C.metal_prep_device_name())
}

// VTEncoder wraps Apple Silicon hardware VideoToolbox (VTCompressionSession)
// for zero-copy CVPixelBuffer -> Annex-B H.264/HEVC (4:2:0 or 4:4:4) encoding.
type VTEncoder struct {
	mu             sync.Mutex
	handle         *C.VTEncoderHandle
	cfg            EncoderConfig
	usingHW        bool
	encoderID      string
	maxDelayStatus int32
	curBitrateKbps int
	curQuality     float32
	closed         bool
}

func NewVTEncoder(cfg EncoderConfig) (*VTEncoder, error) {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("vt-encoder: invalid dimensions %dx%d", cfg.Width, cfg.Height)
	}
	if cfg.FPS <= 0 {
		cfg.FPS = 60
	}
	if cfg.BitrateKbps <= 0 {
		cfg.BitrateKbps = DefaultBitrateKbps
	}
	if cfg.MaxBitrateKbps <= 0 {
		cfg.MaxBitrateKbps = (cfg.BitrateKbps * 3) / 2
	}
	if cfg.BaseCRF <= 0 {
		cfg.BaseCRF = DefaultBaseCRF
	}
	if cfg.Codec == "" {
		cfg.Codec = CodecTypeH264
	}
	if cfg.Chroma == "" {
		cfg.Chroma = Chroma420
	}

	cCodec := C.int32_t(C.VT_CODEC_H264)
	if cfg.Codec == CodecTypeHEVC {
		cCodec = C.int32_t(C.VT_CODEC_HEVC)
	}
	cChroma := C.int32_t(C.VT_CHROMA_420)
	if cfg.Chroma == Chroma444 {
		cChroma = C.int32_t(C.VT_CHROMA_444)
	}
	lowLat := C.int32_t(0)
	if cfg.LowLatency {
		lowLat = 1
	}

	var status C.int32_t
	h := C.vt_encoder_create(
		C.int32_t(cfg.Width),
		C.int32_t(cfg.Height),
		C.int32_t(cfg.FPS),
		cCodec,
		cChroma,
		C.int32_t(cfg.BitrateKbps),
		C.int32_t(cfg.MaxBitrateKbps),
		lowLat,
		&status,
	)
	if h == nil {
		return nil, fmt.Errorf("vt-encoder: VTCompressionSessionCreate(%s chroma=%s) failed (OSStatus=%d)", cfg.Codec, cfg.Chroma, int(status))
	}

	return &VTEncoder{
		handle:         h,
		cfg:            cfg,
		usingHW:        C.vt_encoder_using_hardware(h) != 0,
		encoderID:      C.GoString(C.vt_encoder_id(h)),
		maxDelayStatus: int32(C.vt_encoder_max_delay_status(h)),
		curBitrateKbps: cfg.BitrateKbps,
		curQuality:     0.78,
	}, nil
}

func (e *VTEncoder) Encode(frame *CapturedFrame, forceIDR bool) (*EncodedFrame, error) {
	if frame == nil {
		return nil, fmt.Errorf("vt-encoder: nil frame")
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.handle == nil {
		return nil, ErrEncoderClosed
	}

	forceC := C.int32_t(0)
	if forceIDR {
		forceC = 1
	}

	var out C.VTEncodedOutput
	var rc C.int32_t

	if frame.NativePixelBuffer != nil {
		rc = C.vt_encoder_encode_pixel_buffer(
			e.handle,
			frame.NativePixelBuffer,
			C.uint64_t(frame.PtsUs),
			forceC,
			&out,
		)
	} else if len(frame.BGRA) > 0 {
		stride := frame.Stride
		if stride <= 0 {
			stride = e.cfg.Width * 4
		}
		rc = C.vt_encoder_encode_bgra(
			e.handle,
			(*C.uint8_t)(unsafe.Pointer(&frame.BGRA[0])),
			C.int32_t(stride),
			C.uint64_t(frame.PtsUs),
			forceC,
			&out,
		)
	} else {
		return nil, fmt.Errorf("vt-encoder: frame contains neither NativePixelBuffer nor BGRA data")
	}

	if rc < 0 {
		return nil, fmt.Errorf("vt-encoder: hardware encode failed (rc=%d OSStatus=%d)", int(rc), int(out.status))
	}
	if rc == 0 || out.size <= 0 || out.data == nil {
		return nil, nil
	}

	annexB := C.GoBytes(unsafe.Pointer(out.data), C.int(out.size))
	return &EncodedFrame{
		Data:         annexB,
		IsKeyframe:   out.is_keyframe != 0,
		Is444:        e.cfg.Chroma == Chroma444,
		EncodeUs:     uint32(out.encode_us),
		EffectiveCRF: e.cfg.BaseCRF,
		BitrateKbps:  e.curBitrateKbps,
		PtsUs:        frame.PtsUs,
	}, nil
}

func (e *VTEncoder) UpdateRate(bitrateKbps int, quality float32) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.handle == nil {
		return ErrEncoderClosed
	}
	if bitrateKbps <= 0 {
		bitrateKbps = e.cfg.BitrateKbps
	}
	if bitrateKbps == e.curBitrateKbps && quality == e.curQuality {
		return nil
	}
	maxKbps := (bitrateKbps * 3) / 2
	if e.cfg.MaxBitrateKbps > 0 && maxKbps > e.cfg.MaxBitrateKbps {
		maxKbps = e.cfg.MaxBitrateKbps
	}
	if maxKbps < bitrateKbps {
		maxKbps = bitrateKbps
	}

	rc := C.vt_encoder_update_rate(e.handle, C.int32_t(bitrateKbps), C.int32_t(maxKbps), C.float(quality))
	if rc != 0 {
		return fmt.Errorf("vt-encoder: VTSessionSetProperty rate update failed (OSStatus=%d)", int(rc))
	}
	e.curBitrateKbps = bitrateKbps
	e.curQuality = quality
	return nil
}

func (e *VTEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(e.cfg.Codec, e.cfg.Chroma, e.cfg.Width, e.cfg.Height, e.cfg.FPS)
}

func (e *VTEncoder) Backend() string {
	if e.usingHW {
		return "videotoolbox-hw"
	}
	return "videotoolbox-sw"
}

func (e *VTEncoder) UsingHardware() bool {
	return e.usingHW
}

func (e *VTEncoder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	if e.handle != nil {
		C.vt_encoder_destroy(e.handle)
		e.handle = nil
	}
	return nil
}

func retainPixelBuffer(ptr unsafe.Pointer) {
	if ptr != nil {
		C.vt_pixel_buffer_retain(ptr)
	}
}

func releasePixelBuffer(ptr unsafe.Pointer) {
	if ptr != nil {
		C.vt_pixel_buffer_release(ptr)
	}
}

func patchH264SPSZeroReorder(nalu []byte) []byte {
	if len(nalu) == 0 {
		return nil
	}
	out := make([]byte, len(nalu)+64)
	n := C.vt_patch_h264_sps_zero_reorder(
		(*C.uint8_t)(unsafe.Pointer(&nalu[0])),
		C.size_t(len(nalu)),
		(*C.uint8_t)(unsafe.Pointer(&out[0])),
		C.size_t(len(out)),
	)
	if n == 0 {
		return nil
	}
	return out[:int(n)]
}
