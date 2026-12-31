//go:build darwin && cgo

package main

/*
#cgo darwin LDFLAGS: -framework AppKit -framework CoreGraphics -framework Foundation
#include "cursor_darwin.h"
*/
import "C"

import (
	"sync"
	"unsafe"
)

// NSCursorProvider performs read-only macOS NSCursor.currentSystemCursor capture
// rendered into unpremultiplied RGBA8888 (capped <= 128x128).
type NSCursorProvider struct {
	mu      sync.Mutex
	rgbaBuf []byte
	closed  bool
}

func NewNSCursorProvider() *NSCursorProvider {
	return &NSCursorProvider{
		rgbaBuf: make([]byte, CursorCaptureMaxDim*CursorCaptureMaxDim*4),
	}
}

func (p *NSCursorProvider) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed
}

func (p *NSCursorProvider) Capture() (CursorSample, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return CursorSample{}, false, nil
	}

	var raw C.PulseDarwinCursor
	n := C.pulse_darwin_capture_cursor(
		(*C.uint8_t)(unsafe.Pointer(&p.rgbaBuf[0])),
		C.int32_t(len(p.rgbaBuf)),
		&raw,
	)
	if n <= 0 {
		return CursorSample{}, false, nil
	}
	rgba := make([]byte, int(n))
	copy(rgba, p.rgbaBuf[:int(n)])
	return CursorSample{
		HotX: uint16(raw.hot_x),
		HotY: uint16(raw.hot_y),
		W:    uint16(raw.width),
		H:    uint16(raw.height),
		RGBA: rgba,
	}, true, nil
}

func (p *NSCursorProvider) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	return nil
}

// NewPlatformCursorProvider returns a deterministic synthetic cursor provider in --demo mode
// and a live read-only macOS NSCursor.currentSystemCursor provider otherwise.
func NewPlatformCursorProvider(demo bool) CursorProvider {
	if demo {
		return NewDemoCursorProvider()
	}
	return NewNSCursorProvider()
}

// NewCursorPlane creates the default platform macOS 0x09 hardware cursor plane.
func NewCursorPlane() *CursorPlane {
	return NewCursorPlaneWithProvider(NewNSCursorProvider())
}

func renderSyntheticDarwinCursorForTest(
	srcW, srcH int,
	ptW, ptH, hotX, hotY float64,
	premulR, premulG, premulB, alpha uint8,
) (CursorSample, bool) {
	buf := make([]byte, CursorCaptureMaxDim*CursorCaptureMaxDim*4)
	var raw C.PulseDarwinCursor
	n := C.pulse_darwin_test_render_synthetic_cursor(
		C.int32_t(srcW),
		C.int32_t(srcH),
		C.double(ptW),
		C.double(ptH),
		C.double(hotX),
		C.double(hotY),
		C.uint8_t(premulR),
		C.uint8_t(premulG),
		C.uint8_t(premulB),
		C.uint8_t(alpha),
		(*C.uint8_t)(unsafe.Pointer(&buf[0])),
		C.int32_t(len(buf)),
		&raw,
	)
	if n <= 0 {
		return CursorSample{}, false
	}
	return CursorSample{
		HotX: uint16(raw.hot_x),
		HotY: uint16(raw.hot_y),
		W:    uint16(raw.width),
		H:    uint16(raw.height),
		RGBA: buf[:int(n)],
	}, true
}
