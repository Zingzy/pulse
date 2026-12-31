//go:build darwin && cgo

package main

/*
#cgo darwin LDFLAGS: -framework AppKit -framework Foundation
#include <stdlib.h>
#include "clipboard_darwin.h"
*/
import "C"

import (
	"errors"
	"os"
	"strings"
	"sync"
	"unsafe"
)

func runningUnderGoTest() bool {
	if len(os.Args) == 0 {
		return false
	}
	bin := os.Args[0]
	return strings.HasSuffix(bin, ".test") || strings.Contains(bin, ".test.")
}

// NSPasteboardClipboard bridges macOS NSPasteboard.generalPasteboard for live
// bidirectional clipboard sync. Writes are strictly blocked when running under `go test`
// so automated tests can never overwrite the user's real macOS clipboard.
type NSPasteboardClipboard struct {
	mu sync.Mutex
}

func NewNSPasteboardClipboard() *NSPasteboardClipboard {
	return &NSPasteboardClipboard{}
}

func (p *NSPasteboardClipboard) ChangeCount() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return int64(C.pulse_darwin_pasteboard_change_count())
}

func (p *NSPasteboardClipboard) Read() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	var cOut *C.char
	n := C.pulse_darwin_pasteboard_read_string(&cOut, C.int32_t(maxClipboardBytes))
	if n < 0 {
		return "", errors.New("pulse-v8-gpu: NSPasteboard read failed")
	}
	if n == 0 || cOut == nil {
		return "", nil
	}
	defer C.free(unsafe.Pointer(cOut))
	return C.GoStringN(cOut, C.int(n)), nil
}

func (p *NSPasteboardClipboard) Write(text string) error {
	if runningUnderGoTest() {
		return ErrClipboardWriteBlockedInTest
	}
	text = truncateClipboardUTF8(text, maxClipboardBytes)

	p.mu.Lock()
	defer p.mu.Unlock()

	var cStr *C.char
	if len(text) > 0 {
		cStr = C.CString(text)
		defer C.free(unsafe.Pointer(cStr))
	}
	if rc := C.pulse_darwin_pasteboard_write_string(cStr, C.int32_t(len(text))); rc != 0 {
		return errors.New("pulse-v8-gpu: NSPasteboard write failed")
	}
	return nil
}

// NewPlatformClipboard returns MemoryClipboard in --demo mode (or under `go test`) so
// tests never touch macOS NSPasteboard, and NSPasteboardClipboard in live production mode.
func NewPlatformClipboard(demo bool) ClipboardProvider {
	if demo || runningUnderGoTest() {
		return NewMemoryClipboard()
	}
	return NewNSPasteboardClipboard()
}

var _ ClipboardProvider = (*NSPasteboardClipboard)(nil)

func newNativePasteboardForTest() ClipboardProvider {
	return NewNSPasteboardClipboard()
}
