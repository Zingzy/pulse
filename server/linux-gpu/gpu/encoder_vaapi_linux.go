//go:build linux && cgo

package gpu

/*
#cgo linux CFLAGS: -std=c11 -O3 -Wall -Wextra
#cgo linux LDFLAGS: -ldl
#include <stdlib.h>
#include "vaapi_loader.h"
*/
import "C"

import (
	"fmt"
	"sync"
	"unsafe"
)

// VAAPIEncoder wraps the dynamically loaded libva.so.2 + libva-drm.so.2 zero-copy DMA-BUF
// encoder for Intel (QSV/iHD) and AMD (VCN/RadeonSI) GPUs on Linux.
type VAAPIEncoder struct {
	mu          sync.Mutex
	cfg         EncoderConfig
	plan        VAAPIEncodePlan
	handle      *C.PulseVAAPIEncoder
	entrypoint  int32
	closed      bool
	bitrateKbps int
}

// NewVAAPIEncoder initializes a VA-API DRM render-node encoder session via dlopen.
func NewVAAPIEncoder(cfg EncoderConfig) (*VAAPIEncoder, error) {
	plan, err := BuildVAAPIEncodePlan(cfg)
	if err != nil {
		return nil, err
	}
	norm, _ := cfg.Normalize()

	cNode := C.CString(plan.DRMRenderNode)
	defer C.free(unsafe.Pointer(cNode))

	prefLP := C.int(0)
	if plan.PreferLowPower {
		prefLP = 1
	}

	cCfg := C.PulseVAAPIConfig{
		drm_node:         cNode,
		profile:          C.int32_t(plan.Profile),
		rt_format:        C.uint32_t(plan.RTFormat),
		width:            C.uint32_t(plan.Width),
		height:           C.uint32_t(plan.Height),
		fps:              C.uint32_t(plan.FPS),
		bitrate_bps:      C.uint32_t(plan.BitrateBps),
		intra_period:     C.uint32_t(plan.IntraPeriod),
		prefer_low_power: prefLP,
	}

	var errBuf [256]C.char
	handle := C.pulse_vaapi_create(&cCfg, &errBuf[0], C.size_t(len(errBuf)))
	if handle == nil {
		return nil, fmt.Errorf("%w: vaapi init: %s", ErrBackendUnavailable, C.GoString(&errBuf[0]))
	}

	return &VAAPIEncoder{
		cfg:         norm,
		plan:        plan,
		handle:      handle,
		entrypoint:  int32(C.pulse_vaapi_entrypoint(handle)),
		bitrateKbps: norm.BitrateKbps,
	}, nil
}

// Encode submits either a zero-copy DRM_PRIME_2 DMA-BUF surface or host NV12 planes to VA-API.
func (e *VAAPIEncoder) Encode(frame *CapturedFrame, forceIDR bool) (*EncodedFrame, error) {
	if frame == nil {
		return nil, fmt.Errorf("%w: nil frame", ErrInvalidConfig)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed || e.handle == nil {
		return nil, ErrEncoderClosed
	}

	var res C.PulseVAAPIEncodeResult
	var errBuf [256]C.char
	forceFlag := C.int(0)
	if forceIDR {
		forceFlag = 1
	}

	var rc C.int
	if frame.IsZeroCopyDMABuf() {
		packed, err := PackDRMPrime2Descriptor(frame.DMABuf)
		if err != nil {
			return nil, err
		}
		var cDesc C.PulseVADRMPRIMESurfaceDescriptor
		cDesc.fourcc = C.uint32_t(packed.FourCC)
		cDesc.width = C.uint32_t(packed.Width)
		cDesc.height = C.uint32_t(packed.Height)
		cDesc.num_objects = C.uint32_t(packed.NumObjects)
		for i := uint32(0); i < packed.NumObjects && i < 4; i++ {
			cDesc.objects[i].fd = C.int(packed.Objects[i].FD)
			cDesc.objects[i].size = C.uint32_t(packed.Objects[i].Size)
			cDesc.objects[i].drm_format_modifier = C.uint64_t(packed.Objects[i].DRMFormatModifier)
		}
		cDesc.num_layers = C.uint32_t(packed.NumLayers)
		for i := uint32(0); i < packed.NumLayers && i < 4; i++ {
			cDesc.layers[i].drm_format = C.uint32_t(packed.Layers[i].DRMFormat)
			cDesc.layers[i].num_planes = C.uint32_t(packed.Layers[i].NumPlanes)
			for p := uint32(0); p < packed.Layers[i].NumPlanes && p < 4; p++ {
				cDesc.layers[i].object_index[p] = C.uint32_t(packed.Layers[i].ObjectIndex[p])
				cDesc.layers[i].offset[p] = C.uint32_t(packed.Layers[i].Offset[p])
				cDesc.layers[i].pitch[p] = C.uint32_t(packed.Layers[i].Pitch[p])
			}
		}

		rc = C.pulse_vaapi_encode_dmabuf(
			e.handle,
			&cDesc,
			C.uint64_t(frame.PtsUs),
			forceFlag,
			&res,
			&errBuf[0],
			C.size_t(len(errBuf)),
		)
	} else if len(frame.NV12Y) > 0 {
		yPtr := (*C.uint8_t)(unsafe.Pointer(&frame.NV12Y[0]))
		var uvPtr *C.uint8_t
		if len(frame.NV12UV) > 0 {
			uvPtr = (*C.uint8_t)(unsafe.Pointer(&frame.NV12UV[0]))
		}
		rc = C.pulse_vaapi_encode_nv12(
			e.handle,
			yPtr,
			C.uint32_t(frame.Width),
			uvPtr,
			C.uint32_t(frame.Width),
			C.uint64_t(frame.PtsUs),
			forceFlag,
			&res,
			&errBuf[0],
			C.size_t(len(errBuf)),
		)
	} else {
		return nil, fmt.Errorf("%w: VAAPI requires DMA-BUF descriptor or NV12 host planes", ErrDMABufUnsupported)
	}

	if rc != 0 {
		return nil, fmt.Errorf("vaapi encode failed: %s", C.GoString(&errBuf[0]))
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
	}, nil
}

func (e *VAAPIEncoder) UpdateRate(bitrateKbps int, _ float32) error {
	if bitrateKbps < MinBitrateKbps {
		bitrateKbps = MinBitrateKbps
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed || e.handle == nil {
		return ErrEncoderClosed
	}

	var errBuf [256]C.char
	rc := C.pulse_vaapi_update_rate(e.handle, C.uint32_t(bitrateKbps*1000), &errBuf[0], C.size_t(len(errBuf)))
	if rc != 0 {
		return fmt.Errorf("vaapi update rate: %s", C.GoString(&errBuf[0]))
	}
	e.bitrateKbps = bitrateKbps
	return nil
}

func (e *VAAPIEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(e.cfg.Codec, e.cfg.Chroma, e.cfg.Width, e.cfg.Height, e.cfg.FPS)
}

func (e *VAAPIEncoder) Backend() string {
	if e.entrypoint == VAEntrypointEncSliceLP {
		return "linux-vaapi-dmabuf-lp"
	}
	return "linux-vaapi-dmabuf"
}

func (e *VAAPIEncoder) UsingHardware() bool { return true }

func (e *VAAPIEncoder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	if e.handle != nil {
		C.pulse_vaapi_destroy(e.handle)
		e.handle = nil
	}
	return nil
}

var _ VideoEncoder = (*VAAPIEncoder)(nil)
