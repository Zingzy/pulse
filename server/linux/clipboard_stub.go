//go:build !linux

package main

// SetClipboard is a safe no-op stub on non-Linux hosts.
func SetClipboard(display, text string) error {
	_, _ = display, text
	return nil
}

// GetClipboard is a safe no-op stub on non-Linux hosts.
func GetClipboard(display string) (string, error) {
	_ = display
	return "", nil
}
