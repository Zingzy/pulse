//go:build !darwin || !cgo

package main

// NewPlatformClipboard returns an in-memory clipboard on non-darwin builds.
func NewPlatformClipboard(_ bool) ClipboardProvider {
	return NewMemoryClipboard()
}

func newNativePasteboardForTest() ClipboardProvider {
	return nil
}
