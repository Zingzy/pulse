//go:build !darwin || !cgo

package main

// NewPlatformInputInjector returns a no-op stub on non-macOS builds.
func NewPlatformInputInjector(_ bool) InputInjector {
	return &NoopInputInjector{}
}
