//go:build linux && cgo

package gpu

/*
#cgo linux CFLAGS: -std=c11 -O3 -Wall -Wextra
#cgo linux LDFLAGS: -ldl
#include "nvenc_loader.h"
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// NVENCEncoder wraps the dynamically loaded libnvidia-encode.so.1 v12 hardware encoder
// supporting H.264 High / High 4:4:4 Predictive and HEVC Main / Main 4:4:4 (FRExt)
// with P1 ultra-low-latency tuning, zero B-frames, rolling intra-refresh, and DMA-BUF zero-copy.
type NVENCEncoder struct {
	mu          sync.Mutex
	cfg         EncoderConfig
	plan        NVENCProfilePlan
	handle      *C.PulseNVENCEncoder
	closed      bool
	bitrateKbps int
}

// NewNVENCEncoder initializes an NVIDIA NVENC v12 hardware encoder session via dlopen.
func NewNVENCEncoder(cfg EncoderConfig) (*NVENCEncoder, error) {
	plan, err := BuildNVENCProfilePlan(cfg)
	if err != nil {
		return nil, err
	}
	norm, _ := cfg.Normalize()

	cCfg := C.PulseNVENCConfig{
		width:                C.uint32_t(plan.Width),
		height:               C.uint32_t(plan.Height),
		fps:                  C.uint32_t(plan.FPS),
		codec:                C.PULSE_NVENC_CODEC_H264,
		is_444:               0,
		buffer_format:        C.uint32_t(plan.BufferFormat),
		bitrate_kbps:         C.uint32_t(norm.BitrateKbps),
		max_bitrate_kbps:     C.uint32_t(norm.MaxBitrateKbps),
		intra_refresh_period: C.uint32_t(plan.IntraRefreshPeriod),
		intra_refresh_count:  C.uint32_t(plan.IntraRefreshCount),
		cuda_device_index:    0,
	}
	if norm.Codec == CodecTypeHEVC {
		cCfg.codec = C.PULSE_NVENC_CODEC_HEVC
	}
	if norm.Chroma == Chroma444 {
		cCfg.is_444 = 1
	}

	var errBuf [256]C.char
	handle := C.pulse_nvenc_create(&cCfg, &errBuf[0], C.size_t(len(errBuf)))
	if handle == nil {
		return nil, fmt.Errorf("%w: nvenc init: %s", ErrBackendUnavailable, C.GoString(&errBuf[0]))
	}

	return &NVENCEncoder{
		cfg:         norm,
		plan:        plan,
		handle:      handle,
		bitrateKbps: norm.BitrateKbps,
	}, nil
}

// Encode submits either a zero-copy DMA-BUF surface or a host BGRA/NV12/YUV444 frame to NVENC.
func (e *NVENCEncoder) Encode(frame *CapturedFrame, forceIDR bool) (*EncodedFrame, error) {
	if frame == nil {
		return nil, fmt.Errorf("%w: nil frame", ErrInvalidConfig)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed || e.handle == nil {
		return nil, ErrEncoderClosed
	}

	var res C.PulseNVENCEncodeResult
	var errBuf [256]C.char
	forceFlag := C.int(0)
	if forceIDR {
		forceFlag = 1
	}

	var rc C.int
	if frame.IsZeroCopyDMABuf() {
		p0 := frame.DMABuf.Planes[0]
		fmtCode := NVENCBufferFormatForPixelFormat(frame.Format, e.cfg.Chroma)
		rc = C.pulse_nvenc_encode_dmabuf(
			e.handle,
			C.int(p0.FD),
			C.uint32_t(frame.DMABuf.Width),
			C.uint32_t(frame.DMABuf.Height),
			C.uint32_t(p0.Stride),
			C.uint32_t(p0.Size),
			C.uint32_t(fmtCode),
			C.uint64_t(frame.PtsUs),
			forceFlag,
			&res,
			&errBuf[0],
			C.size_t(len(errBuf)),
		)
	} else {
		var p0, p1, p2 *C.uint8_t
		var s0, s1, s2 C.uint32_t
		fmtCode := NVENCBufferFormatForPixelFormat(frame.Format, e.cfg.Chroma)

		switch {
		case len(frame.YUV444Planes[0]) > 0:
			fmtCode = NVENCBufferFormatYUV444
			p0 = (*C.uint8_t)(unsafe.Pointer(&frame.YUV444Planes[0][0]))
			s0 = C.uint32_t(frame.Width)
			if len(frame.YUV444Planes[1]) > 0 {
				p1 = (*C.uint8_t)(unsafe.Pointer(&frame.YUV444Planes[1][0]))
				s1 = C.uint32_t(frame.Width)
			}
			if len(frame.YUV444Planes[2]) > 0 {
				p2 = (*C.uint8_t)(unsafe.Pointer(&frame.YUV444Planes[2][0]))
				s2 = C.uint32_t(frame.Width)
			}
		case len(frame.NV12Y) > 0:
			fmtCode = NVENCBufferFormatNV12
			p0 = (*C.uint8_t)(unsafe.Pointer(&frame.NV12Y[0]))
			s0 = C.uint32_t(frame.Width)
			if len(frame.NV12UV) > 0 {
				p1 = (*C.uint8_t)(unsafe.Pointer(&frame.NV12UV[0]))
				s1 = C.uint32_t(frame.Width)
			}
		case len(frame.BGRA) > 0:
			fmtCode = NVENCBufferFormatARGB
			p0 = (*C.uint8_t)(unsafe.Pointer(&frame.BGRA[0]))
			stride := frame.Stride
			if stride <= 0 {
				stride = frame.Width * 4
			}
			s0 = C.uint32_t(stride)
		default:
			return nil, fmt.Errorf("%w: frame carries neither DMA-BUF nor host pixel data", ErrInvalidConfig)
		}

		rc = C.pulse_nvenc_encode_host(
			e.handle,
			p0, s0,
			p1, s1,
			p2, s2,
			C.uint32_t(fmtCode),
			C.uint64_t(frame.PtsUs),
			forceFlag,
			&res,
			&errBuf[0],
			C.size_t(len(errBuf)),
		)
	}

	if rc != 0 {
		return nil, fmt.Errorf("nvenc encode failed: %s", C.GoString(&errBuf[0]))
	}

	payload := C.GoBytes(unsafe.Pointer(res.data), C.int(res.size))
	return &EncodedFrame{
		Data:         payload,
		IsKeyframe:   res.is_keyframe != 0,
		Is444:        e.cfg.Chroma == Chroma444,
		IsHEVC:       e.cfg.Codec == CodecTypeHEVC,
		EncodeUs:     uint32(res.encode_us),
		EffectiveCRF: e.cfg.BaseCRF,
		BitrateKbps:  e.bitrateKbps,
		PtsUs:        uint64(res.pts_us),
		IntraRefresh: true,
	}, nil
}

// UpdateRate dynamically reconfigures NVENC CBR/VBV bitrate without resetting the session.
func (e *NVENCEncoder) UpdateRate(bitrateKbps int, _ float32) error {
	if bitrateKbps < MinBitrateKbps {
		bitrateKbps = MinBitrateKbps
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed || e.handle == nil {
		return ErrEncoderClosed
	}

	var errBuf [256]C.char
	rc := C.pulse_nvenc_update_rate(
		e.handle,
		C.uint32_t(bitrateKbps),
		C.uint32_t(bitrateKbps),
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if rc != 0 {
		return fmt.Errorf("nvenc update rate: %s", C.GoString(&errBuf[0]))
	}
	e.bitrateKbps = bitrateKbps
	return nil
}

func (e *NVENCEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(e.cfg.Codec, e.cfg.Chroma, e.cfg.Width, e.cfg.Height, e.cfg.FPS)
}

func (e *NVENCEncoder) Backend() string   { return "linux-nvenc-v12" }
func (e *NVENCEncoder) UsingHardware() bool { return true }

func (e *NVENCEncoder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	if e.handle != nil {
		C.pulse_nvenc_destroy(e.handle)
		e.handle = nil
	}
	return nil
}

var _ VideoEncoder = (*NVENCEncoder)(nil)
