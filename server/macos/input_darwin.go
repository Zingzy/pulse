//go:build darwin && cgo

package main

/*
#include <stdlib.h>
#include "sck_capture_darwin.h"
*/
import "C"

import (
	"log"
	"sync"
	"sync/atomic"
	"unsafe"
)

// CGInputInjector translates Pulse v8 input events into real macOS CoreGraphics
// HID events (CGEventCreateMouseEvent, CGEventCreateScrollWheelEvent with
// kCGScrollEventUnitPixel, and CGEventCreateKeyboardEvent).
//
// It strictly respects BOTH the explicit --allow-input flag (via GuardedInputInjector)
// and macOS TCC Accessibility (AXIsProcessTrusted()).
type CGInputInjector struct {
	mu           sync.Mutex
	handle       *C.CGInputHandle
	warnedNoPriv atomic.Bool
}

func NewCGInputInjector() *CGInputInjector {
	return &CGInputInjector{
		handle: C.cg_input_create(),
	}
}

func (i *CGInputInjector) checkAccess() bool {
	if PreflightAccessibility() {
		return true
	}
	if i.warnedNoPriv.CompareAndSwap(false, true) {
		log.Printf("pulse-v8-gpu: Accessibility permission not granted; remote mouse/keyboard input disabled (enable in System Settings -> Privacy & Security -> Accessibility)")
	}
	return false
}

func (i *CGInputInjector) Move(nx, ny float64) {
	if !i.checkAccess() {
		return
	}
	i.mu.Lock()
	h := i.handle
	i.mu.Unlock()
	if h != nil {
		C.cg_input_move(h, C.double(ClampNormalized(nx)), C.double(ClampNormalized(ny)))
	}
}

func (i *CGInputInjector) Button(button byte, down bool, nx, ny float64) {
	if !i.checkAccess() {
		return
	}
	i.mu.Lock()
	h := i.handle
	i.mu.Unlock()
	if h != nil {
		d := C.int32_t(0)
		if down {
			d = 1
		}
		C.cg_input_button(h, C.uint8_t(button), d, C.double(ClampNormalized(nx)), C.double(ClampNormalized(ny)))
	}
}

func (i *CGInputInjector) Wheel(dx, dy int) {
	if !i.checkAccess() {
		return
	}
	i.mu.Lock()
	h := i.handle
	i.mu.Unlock()
	if h != nil {
		C.cg_input_wheel(h, C.int32_t(dx), C.int32_t(dy))
	}
}

func (i *CGInputInjector) WheelPixels(hasPos bool, nx, ny, dx, dy float64) {
	if !i.checkAccess() {
		return
	}
	i.mu.Lock()
	h := i.handle
	i.mu.Unlock()
	if h != nil {
		hp := C.int32_t(0)
		if hasPos {
			hp = 1
		}
		C.cg_input_wheel_pixels(h, hp, C.double(ClampNormalized(nx)), C.double(ClampNormalized(ny)), C.double(dx), C.double(dy))
	}
}

func (i *CGInputInjector) Key(keysym uint32, down bool) {
	if !i.checkAccess() {
		return
	}
	i.mu.Lock()
	h := i.handle
	i.mu.Unlock()
	if h != nil {
		d := C.int32_t(0)
		if down {
			d = 1
		}
		C.cg_input_key(h, C.uint32_t(keysym), d)
	}
}

func (i *CGInputInjector) Paste(text string) {
	if text == "" || !i.checkAccess() {
		return
	}
	i.mu.Lock()
	h := i.handle
	i.mu.Unlock()
	if h != nil {
		cs := C.CString(text)
		defer C.free(unsafe.Pointer(cs))
		C.cg_input_paste(h, cs)
	}
}

func (i *CGInputInjector) ReleaseAll() {
	i.mu.Lock()
	h := i.handle
	i.mu.Unlock()
	if h != nil {
		C.cg_input_release_all(h)
	}
}

func (i *CGInputInjector) Close() {
	i.mu.Lock()
	h := i.handle
	i.handle = nil
	i.mu.Unlock()
	if h != nil {
		C.cg_input_destroy(h)
	}
}

// NewPlatformInputInjector returns a live CoreGraphics injector ONLY when allowInput is true.
// When allowInput is false (the safe default for tests and view-only sessions), it returns
// a no-op injector so no real OS mouse or keyboard events can ever be dispatched.
func NewPlatformInputInjector(allowInput bool) InputInjector {
	if !allowInput {
		return &NoopInputInjector{}
	}
	return NewGuardedInputInjector(true, NewCGInputInjector())
}

var _ InputInjector = (*CGInputInjector)(nil)
