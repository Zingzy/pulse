//go:build !linux

package main

// ApplyDisplayResize is a no-op stub on non-Linux hosts.
func ApplyDisplayResize(display string, width, height, fps int) error {
	_, _, _, _ = display, width, height, fps
	return nil
}
