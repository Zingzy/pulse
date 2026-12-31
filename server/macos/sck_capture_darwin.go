//go:build darwin && cgo

package main

/*
#include <stdlib.h>
#include "sck_capture_darwin.h"
#include "vt_encoder_darwin.h"
*/
import "C"

import (
	"context"
	"fmt"
	"sync"
	"unsafe"
)

// PreflightScreenCapture reports whether macOS TCC Screen Recording permission is currently granted.
func PreflightScreenCapture() bool {
	return C.sck_preflight_screen_capture() != 0
}

// PreflightAccessibility reports whether macOS TCC Accessibility permission is currently granted.
func PreflightAccessibility() bool {
	return C.cg_preflight_accessibility() != 0
}

// MainDisplayRetinaDimensions returns the main display's native Retina backing pixel dimensions.
func MainDisplayRetinaDimensions() (int, int) {
	var w, h C.int32_t
	C.sck_main_display_pixel_size(&w, &h)
	if w <= 0 || h <= 0 {
		return 1920, 1080
	}
	return int(w), int(h)
}

// SCKCapturer wraps native macOS ScreenCaptureKit (SCStream) zero-copy IOSurface capture
// with optional 48 kHz stereo system audio capture (SCStreamConfiguration.capturesAudio = YES).
type SCKCapturer struct {
	mu               sync.Mutex
	handle           *C.SCKCaptureHandle
	width            int
	height           int
	fps              int
	chroma           ChromaMode
	captureAudio     bool
	hideRemoteCursor bool
	started          bool
}

func NewSCKCapturer(width, height, fps int) (*SCKCapturer, error) {
	return NewSCKCapturerWithCursorOptions(width, height, fps, Chroma420, false, false)
}

func NewSCKCapturerForChroma(width, height, fps int, chroma ChromaMode) (*SCKCapturer, error) {
	return NewSCKCapturerWithCursorOptions(width, height, fps, chroma, false, false)
}

func NewSCKCapturerWithOptions(width, height, fps int, chroma ChromaMode, captureAudio bool) (*SCKCapturer, error) {
	return NewSCKCapturerWithCursorOptions(width, height, fps, chroma, captureAudio, false)
}

func NewSCKCapturerWithCursorOptions(
	width, height, fps int,
	chroma ChromaMode,
	captureAudio bool,
	hideRemoteCursor bool,
) (*SCKCapturer, error) {
	if !PreflightScreenCapture() {
		return nil, fmt.Errorf(
			"%w: enable Screen Recording in System Settings -> Privacy & Security -> Screen & System Audio Recording, or launch with -demo to run real VideoToolbox hardware encoding without Screen Recording permission",
			ErrPermissionDenied,
		)
	}
	cChroma := C.int32_t(0)
	if chroma == Chroma444 {
		cChroma = 1
	}
	cAudio := C.int32_t(0)
	if captureAudio {
		cAudio = 1
	}
	cHideCursor := C.int32_t(0)
	if hideRemoteCursor {
		cHideCursor = 1
	}
	var errBuf [512]C.char
	h := C.sck_capture_create_with_options(
		C.int32_t(width),
		C.int32_t(height),
		C.int32_t(fps),
		cChroma,
		cAudio,
		cHideCursor,
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if h == nil {
		return nil, fmt.Errorf("%w: %s", ErrPermissionDenied, C.GoString(&errBuf[0]))
	}
	return &SCKCapturer{
		handle:           h,
		width:            int(C.sck_capture_width(h)),
		height:           int(C.sck_capture_height(h)),
		fps:              fps,
		chroma:           chroma,
		captureAudio:     captureAudio,
		hideRemoteCursor: hideRemoteCursor,
	}, nil
}

func (c *SCKCapturer) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handle == nil {
		return fmt.Errorf("sck-capture: capturer closed")
	}
	if c.started {
		return nil
	}
	var errBuf [512]C.char
	if rc := C.sck_capture_start(c.handle, &errBuf[0], C.size_t(len(errBuf))); rc != 0 {
		return fmt.Errorf("sck-capture: start failed: %s", C.GoString(&errBuf[0]))
	}
	c.started = true
	return nil
}

func (c *SCKCapturer) WaitFrame(timeoutMs int) (*CapturedFrame, error) {
	c.mu.Lock()
	h := c.handle
	c.mu.Unlock()
	if h == nil {
		return nil, fmt.Errorf("sck-capture: closed")
	}

	var raw C.SCKCapturedFrame
	rc := C.sck_capture_wait_frame(h, C.int32_t(timeoutMs), &raw)
	if rc == 0 {
		return nil, ErrNoFrameAvailable
	}
	if rc < 0 || raw.pixel_buffer == nil {
		return nil, fmt.Errorf("sck-capture: stream stopped")
	}

	pb := raw.pixel_buffer
	return &CapturedFrame{
		Width:             int(raw.width),
		Height:            int(raw.height),
		GrabUs:            uint32(raw.grab_us),
		DirtyPct:          float32(raw.dirty_pct),
		DirtyRects:        int(raw.dirty_rects),
		HasDirty:          raw.has_dirty != 0,
		NativePixelBuffer: pb,
		releaseFn: func() {
			releasePixelBuffer(pb)
		},
	}, nil
}

func (c *SCKCapturer) Stop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.handle != nil {
		C.sck_capture_destroy(c.handle)
		c.handle = nil
		c.started = false
	}
	return nil
}

func (c *SCKCapturer) Dimensions() (int, int) {
	c.mu.Lock()
	h := c.handle
	w, ht := c.width, c.height
	c.mu.Unlock()
	if h != nil {
		if rw := int(C.sck_capture_width(h)); rw > 0 {
			w = rw
		}
		if rh := int(C.sck_capture_height(h)); rh > 0 {
			ht = rh
		}
	}
	return w, ht
}

func (c *SCKCapturer) Backend() string {
	return "screencapturekit-zerocopy"
}

// WaitAudio blocks up to timeoutMs for the next 20ms 48kHz stereo Int16 LE PCM frame from SCK.
func (c *SCKCapturer) WaitAudio(timeoutMs int) ([]byte, uint64, error) {
	c.mu.Lock()
	h := c.handle
	c.mu.Unlock()
	if h == nil {
		return nil, 0, ErrEncoderClosed
	}
	buf := make([]byte, AudioDefaultPCMBytes)
	var tsUs C.uint64_t
	n := C.sck_capture_wait_audio(
		h,
		C.int32_t(timeoutMs),
		(*C.uint8_t)(unsafe.Pointer(&buf[0])),
		C.int32_t(len(buf)),
		&tsUs,
	)
	if n == 0 {
		return nil, 0, ErrNoFrameAvailable
	}
	if n < 0 {
		return nil, 0, ErrEncoderClosed
	}
	return buf[:int(n)], uint64(tsUs), nil
}

// SCKAudioSource adapts an active SCKCapturer's SCStreamOutputTypeAudio stream to AudioSource.
type SCKAudioSource struct {
	cap *SCKCapturer
}

func (s *SCKAudioSource) Start() error { return nil }

func (s *SCKAudioSource) NextPCM(ctx context.Context) ([]byte, uint64, byte, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, 0, 0, ctx.Err()
		default:
		}
		pcm, tsUs, err := s.cap.WaitAudio(50)
		if err == ErrNoFrameAvailable {
			continue
		}
		if err != nil {
			return nil, 0, 0, err
		}
		return pcm, tsUs, AudioFlagPCM16, nil
	}
}

func (s *SCKAudioSource) Stop() error        { return nil }
func (s *SCKAudioSource) SampleRate() uint32 { return AudioDefaultSampleRate }
func (s *SCKAudioSource) Channels() uint16   { return AudioDefaultChannels }
func (s *SCKAudioSource) Backend() string    { return "screencapturekit-audio-48k" }

// sckConvertFloat32ToPCM16Go exposes the C Float32->Int16 stereo converter for unit tests.
func sckConvertFloat32ToPCM16Go(left, right []float32, numFrames, srcChannels int, nonInterleaved bool) []int16 {
	if numFrames <= 0 || len(left) == 0 {
		return nil
	}
	out := make([]int16, numFrames*2)
	var rPtr *C.float
	if len(right) > 0 {
		rPtr = (*C.float)(unsafe.Pointer(&right[0]))
	}
	ni := C.int32_t(0)
	if nonInterleaved {
		ni = 1
	}
	n := C.sck_convert_float32_to_pcm16_interleaved(
		(*C.float)(unsafe.Pointer(&left[0])),
		rPtr,
		C.int32_t(numFrames),
		C.int32_t(srcChannels),
		ni,
		(*C.int16_t)(unsafe.Pointer(&out[0])),
	)
	if n <= 0 {
		return nil
	}
	return out[:int(n)*2]
}

// Platform factories for darwin && cgo.
func NewPlatformEncoder(cfg EncoderConfig) (FrameEncoder, error) {
	return NewVTEncoder(cfg)
}

func NewPlatformCapturer(width, height, fps int, chroma ChromaMode, demo bool) (FrameCapturer, error) {
	return NewPlatformCapturerWithAudio(width, height, fps, chroma, demo, false)
}

func NewPlatformCapturerWithAudio(width, height, fps int, chroma ChromaMode, demo bool, captureAudio bool) (FrameCapturer, error) {
	return NewPlatformCapturerWithOptions(width, height, fps, chroma, demo, captureAudio, false)
}

func NewPlatformCapturerWithOptions(
	width, height, fps int,
	chroma ChromaMode,
	demo bool,
	captureAudio bool,
	hideRemoteCursor bool,
) (FrameCapturer, error) {
	if demo {
		return NewDemoCapturerForChroma(width, height, fps, chroma)
	}
	return NewSCKCapturerWithCursorOptions(width, height, fps, chroma, captureAudio, hideRemoteCursor)
}

func NewPlatformAudioSource(capSrc FrameCapturer) (AudioSource, error) {
	sck, ok := capSrc.(*SCKCapturer)
	if !ok || sck == nil || !sck.captureAudio {
		return nil, ErrBackendUnavailable
	}
	return &SCKAudioSource{cap: sck}, nil
}
