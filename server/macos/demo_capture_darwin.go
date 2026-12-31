//go:build darwin && cgo

package main

/*
#include "vt_encoder_darwin.h"
#include "metal_prep_darwin.h"
*/
import "C"

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

// DemoPixelFormat chooses the IOSurface pixel format produced by DemoCapturer.
type DemoPixelFormat int

const (
	DemoFormatBGRA DemoPixelFormat = iota
	DemoFormatNV12
	DemoFormat444f
)

type demoPoolEntry struct {
	metalPool *C.MetalDemoPoolHandle
	cpuPool   *C.VTDemoPoolHandle
}

// DemoCapturer generates animated 60/120 Hz IOSurface-backed CVPixelBuffers
// via Apple Silicon Metal GPU compute shaders (444f bi-planar 4:4:4 for zero-CSC
// HEVC 4:4:4, 420f NV12 for 4:2:0, or 32BGRA) with an embedded top-left 80-bit
// glass-to-glass latency barcode and 1px magenta/green chroma test patch.
type DemoCapturer struct {
	mu       sync.Mutex
	pools    map[uint64]demoPoolEntry
	width    int
	height   int
	fps      int
	fmt      DemoPixelFormat
	useMetal bool
	frameIdx atomic.Uint64
	lastGPU  atomic.Uint32
	stopped  atomic.Bool
}

func NewDemoCapturer(width, height, fps int) (*DemoCapturer, error) {
	return NewDemoCapturerFormat(width, height, fps, true)
}

func NewDemoCapturerForChroma(width, height, fps int, chroma ChromaMode) (*DemoCapturer, error) {
	// 4:4:4 uses native bi-planar 444f written directly on Metal GPU (<0.15ms GPU, ~0% CPU),
	// bypassing Apple AVE's ~1.5ms BGRA->YUV444 CSC pass at Retina 3024x1964@120!
	// 4:2:0 uses zero-CSC full-range 420f (NV12) written directly on Metal GPU.
	if chroma == Chroma444 {
		return NewDemoCapturerPixelFormat(width, height, fps, DemoFormat444f, true)
	}
	return NewDemoCapturerPixelFormat(width, height, fps, DemoFormatNV12, true)
}

func NewDemoCapturerFormat(width, height, fps int, nv12 bool) (*DemoCapturer, error) {
	if nv12 {
		return NewDemoCapturerPixelFormat(width, height, fps, DemoFormatNV12, true)
	}
	return NewDemoCapturerPixelFormat(width, height, fps, DemoFormatBGRA, true)
}

func NewDemoCapturerPixelFormat(width, height, fps int, format DemoPixelFormat, preferMetal bool) (*DemoCapturer, error) {
	if width <= 0 || height <= 0 {
		return nil, fmt.Errorf("demo-capture: invalid dimensions %dx%d", width, height)
	}
	if fps <= 0 {
		fps = 60
	}
	d := &DemoCapturer{
		pools:    make(map[uint64]demoPoolEntry, 2),
		width:    width,
		height:   height,
		fps:      fps,
		fmt:      format,
		useMetal: preferMetal && MetalPrepAvailable(),
	}
	if _, err := d.ensurePoolLocked(width, height); err != nil {
		return nil, err
	}
	return d, nil
}

func poolSizeKey(w, h int) uint64 {
	return (uint64(uint32(w)) << 32) | uint64(uint32(h))
}

func (d *DemoCapturer) ensurePoolLocked(w, h int) (demoPoolEntry, error) {
	key := poolSizeKey(w, h)
	if entry, ok := d.pools[key]; ok {
		return entry, nil
	}
	if d.useMetal {
		cFmt := C.int32_t(C.METAL_DEMO_FMT_BGRA)
		switch d.fmt {
		case DemoFormatNV12:
			cFmt = C.int32_t(C.METAL_DEMO_FMT_420F)
		case DemoFormat444f:
			cFmt = C.int32_t(C.METAL_DEMO_FMT_444F)
		}
		mp := C.metal_demo_pool_create(C.int32_t(w), C.int32_t(h), cFmt)
		if mp != nil {
			entry := demoPoolEntry{metalPool: mp}
			d.pools[key] = entry
			return entry, nil
		}
		d.useMetal = false
	}
	nv12Flag := C.int32_t(0)
	if d.fmt == DemoFormatNV12 {
		nv12Flag = 1
	}
	cp := C.vt_demo_pool_create_fmt(C.int32_t(w), C.int32_t(h), nv12Flag)
	if cp == nil {
		return demoPoolEntry{}, fmt.Errorf("demo-capture: failed to allocate IOSurface CVPixelBufferPool (%dx%d)", w, h)
	}
	entry := demoPoolEntry{cpuPool: cp}
	d.pools[key] = entry
	return entry, nil
}

// SetTargetSize dynamically switches DemoCapturer's render dimensions (used by --adaptive-scale)
// while preserving exact 8x12px top-left barcode geometry and caching both pools for 0ms swaps.
func (d *DemoCapturer) SetTargetSize(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("demo-capture: invalid target size %dx%d", w, h)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped.Load() {
		return fmt.Errorf("demo-capture: stopped")
	}
	if _, err := d.ensurePoolLocked(w, h); err != nil {
		return err
	}
	d.width = w
	d.height = h
	return nil
}

func (d *DemoCapturer) Start() error {
	d.stopped.Store(false)
	return nil
}

func (d *DemoCapturer) WaitFrame(_ int) (*CapturedFrame, error) {
	if d.stopped.Load() {
		return nil, fmt.Errorf("demo-capture: stopped")
	}
	d.mu.Lock()
	w, h := d.width, d.height
	entry, ok := d.pools[poolSizeKey(w, h)]
	if !ok || (entry.metalPool == nil && entry.cpuPool == nil) {
		d.mu.Unlock()
		return nil, fmt.Errorf("demo-capture: closed")
	}
	idx := d.frameIdx.Add(1) - 1
	wallUnixUs := uint64(time.Now().UnixMicro())
	var genUs C.uint32_t
	var gpuUs C.uint32_t
	var pb unsafe.Pointer
	if entry.metalPool != nil {
		pb = C.metal_demo_pool_next_frame(entry.metalPool, C.uint64_t(idx), C.uint64_t(wallUnixUs), &genUs, &gpuUs)
		d.lastGPU.Store(uint32(gpuUs))
	} else {
		pb = C.vt_demo_pool_next_frame(entry.cpuPool, C.uint64_t(idx), C.uint64_t(wallUnixUs), &genUs)
	}
	d.mu.Unlock()

	if pb == nil {
		return nil, fmt.Errorf("demo-capture: failed to generate CVPixelBuffer")
	}
	return &CapturedFrame{
		Width:             w,
		Height:            h,
		GrabUs:            uint32(genUs),
		DirtyPct:          22.0,
		DirtyRects:        2,
		HasDirty:          true,
		NativePixelBuffer: pb,
		releaseFn: func() {
			releasePixelBuffer(pb)
		},
	}, nil
}

func (d *DemoCapturer) Stop() error {
	d.stopped.Store(true)
	d.mu.Lock()
	for k, entry := range d.pools {
		if entry.metalPool != nil {
			C.metal_demo_pool_destroy(entry.metalPool)
		}
		if entry.cpuPool != nil {
			C.vt_demo_pool_destroy(entry.cpuPool)
		}
		delete(d.pools, k)
	}
	d.mu.Unlock()
	return nil
}

func (d *DemoCapturer) Dimensions() (int, int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.width, d.height
}

func (d *DemoCapturer) LastGPUUs() uint32 {
	return d.lastGPU.Load()
}

func (d *DemoCapturer) Backend() string {
	if d.useMetal {
		switch d.fmt {
		case DemoFormat444f:
			return "demo-metal-444f"
		case DemoFormatNV12:
			return "demo-metal-420f"
		default:
			return "demo-metal-bgra"
		}
	}
	if d.fmt == DemoFormatNV12 {
		return "demo-cvpixelbuffer-nv12"
	}
	return "demo-cvpixelbuffer-bgra"
}

// MetalFrameScaler scales/converts native IOSurface CVPixelBuffers on Apple Silicon GPU
// into pooled 444f or 420f IOSurfaces for zero-copy --adaptive-scale and live SCK 4:4:4 CSC.
type MetalFrameScaler struct {
	mu     sync.Mutex
	handle *C.MetalScalerHandle
	dstW   int
	dstH   int
	closed bool
}

func NewPlatformFrameScaler(dstW, dstH int, chroma ChromaMode) (GPUFrameScaler, error) {
	if !MetalPrepAvailable() {
		return nil, ErrBackendUnavailable
	}
	cFmt := C.int32_t(C.METAL_DEMO_FMT_444F)
	if chroma != Chroma444 {
		cFmt = C.int32_t(C.METAL_DEMO_FMT_420F)
	}
	h := C.metal_scaler_create(C.int32_t(dstW), C.int32_t(dstH), cFmt)
	if h == nil {
		return nil, fmt.Errorf("metal-scaler: failed to create %dx%d scaler", dstW, dstH)
	}
	return &MetalFrameScaler{
		handle: h,
		dstW:   dstW,
		dstH:   dstH,
	}, nil
}

func (s *MetalFrameScaler) Scale(src *CapturedFrame) (*CapturedFrame, error) {
	if src == nil || src.NativePixelBuffer == nil {
		return nil, fmt.Errorf("metal-scaler: missing native pixel buffer")
	}
	s.mu.Lock()
	if s.closed || s.handle == nil {
		s.mu.Unlock()
		return nil, ErrEncoderClosed
	}
	var convUs C.uint32_t
	pb := C.metal_scaler_convert(s.handle, src.NativePixelBuffer, &convUs)
	dstW, dstH := s.dstW, s.dstH
	s.mu.Unlock()
	if pb == nil {
		return nil, fmt.Errorf("metal-scaler: GPU convert/scale failed")
	}
	return &CapturedFrame{
		Width:             dstW,
		Height:            dstH,
		PtsUs:             src.PtsUs,
		GrabUs:            src.GrabUs,
		ConvertUs:         src.ConvertUs + uint32(convUs),
		DirtyPct:          src.DirtyPct,
		DirtyRects:        src.DirtyRects,
		HasDirty:          src.HasDirty,
		NativePixelBuffer: pb,
		releaseFn: func() {
			releasePixelBuffer(pb)
		},
	}, nil
}

func (s *MetalFrameScaler) Close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		if s.handle != nil {
			C.metal_scaler_destroy(s.handle)
			s.handle = nil
		}
	}
	s.mu.Unlock()
}

func inspectDemoPixelBuffer(pb unsafe.Pointer) ([BarcodePayloadLen]byte, int, bool) {
	var raw [BarcodePayloadLen]byte
	if pb == nil {
		return raw, 0, false
	}
	var delta C.int32_t
	rc := C.metal_inspect_demo_frame(pb, (*C.uint8_t)(unsafe.Pointer(&raw[0])), &delta)
	return raw, int(delta), rc == 0
}

const (
	cvPixelFormat444f uint32 = ('4' << 24) | ('4' << 16) | ('4' << 8) | 'f'
	cvPixelFormat444v uint32 = ('4' << 24) | ('4' << 16) | ('4' << 8) | 'v'
	cvPixelFormatBGRA uint32 = ('B' << 24) | ('G' << 16) | ('R' << 8) | 'A'
)

func nativePixelBufferFormat(pb unsafe.Pointer) uint32 {
	if pb == nil {
		return 0
	}
	return uint32(C.metal_pixel_buffer_format(pb))
}

func isNativePixelBuffer444f(pb unsafe.Pointer) bool {
	pf := nativePixelBufferFormat(pb)
	return pf == cvPixelFormat444f || pf == cvPixelFormat444v
}
