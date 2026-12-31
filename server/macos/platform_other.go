//go:build !darwin || !cgo

package main

import "unsafe"

func PreflightScreenCapture() bool { return false }
func PreflightAccessibility() bool { return false }

func MainDisplayRetinaDimensions() (int, int) { return 1920, 1080 }

func NewPlatformEncoder(cfg EncoderConfig) (FrameEncoder, error) {
	return NewNVENCEncoder(cfg)
}

func NewPlatformCapturer(width, height, fps int, chroma ChromaMode, _ bool) (FrameCapturer, error) {
	return NewDXGICapturer(width, height, fps)
}

func NewPlatformCapturerWithAudio(width, height, fps int, chroma ChromaMode, demo bool, _ bool) (FrameCapturer, error) {
	return NewPlatformCapturer(width, height, fps, chroma, demo)
}

func NewPlatformCapturerWithOptions(width, height, fps int, chroma ChromaMode, demo bool, _ bool, _ bool) (FrameCapturer, error) {
	return NewPlatformCapturer(width, height, fps, chroma, demo)
}

func NewPlatformFrameScaler(_, _ int, _ ChromaMode) (GPUFrameScaler, error) {
	return nil, ErrBackendUnavailable
}

func NewPlatformAudioSource(capSrc FrameCapturer) (AudioSource, error) {
	_ = capSrc
	return nil, ErrBackendUnavailable
}

func isNativePixelBuffer444f(_ unsafe.Pointer) bool { return false }
