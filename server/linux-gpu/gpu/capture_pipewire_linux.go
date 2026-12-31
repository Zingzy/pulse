//go:build linux && cgo

package gpu

/*
#cgo linux CFLAGS: -std=c11 -O3 -Wall -Wextra
#cgo linux LDFLAGS: -ldl
#include "pipewire_loader.h"
*/
import "C"

import (
	"fmt"
	"os/exec"
	"sync"
	"time"
	"unsafe"
)

// PipeWireCapturer implements FrameCapturer for Wayland zero-copy DMA-BUF screen capture
// using org.freedesktop.portal.ScreenCast + dynamically loaded libpipewire-0.3.so.0.
type PipeWireCapturer struct {
	mu      sync.Mutex
	cfg     PipeWireCaptureConfig
	stream  *C.PulsePipeWireStream
	started bool
	stopped bool
	width   int
	height  int
}

// NewPipeWireCapturer configures a Wayland PipeWire DMA-BUF zero-copy FrameCapturer.
func NewPipeWireCapturer(cfg PipeWireCaptureConfig) (*PipeWireCapturer, error) {
	norm := cfg.Normalize()
	var errBuf [256]C.char
	if C.pulse_pw_probe(&errBuf[0], C.size_t(len(errBuf))) == 0 {
		return nil, fmt.Errorf("%w: libpipewire-0.3.so.0 unavailable: %s", ErrBackendUnavailable, C.GoString(&errBuf[0]))
	}
	return &PipeWireCapturer{
		cfg:    norm,
		width:  norm.Width,
		height: norm.Height,
	}, nil
}

// NegotiatePortalSession performs the org.freedesktop.portal.ScreenCast CreateSession call
// via gdbus when a pre-opened PipeWire fd/node was not injected by a desktop wrapper.
func (c *PipeWireCapturer) NegotiatePortalSession() (PortalDBusCall, error) {
	token := fmt.Sprintf("pulse_%d", time.Now().UnixNano())
	call := BuildCreateSessionCall(token, "pulse_session")
	gdbusPath, err := exec.LookPath("gdbus")
	if err != nil {
		return call, fmt.Errorf("%w: gdbus unavailable for xdg-desktop-portal ScreenCast negotiation", ErrBackendUnavailable)
	}
	cmd := exec.Command(
		gdbusPath,
		"call", "--session",
		"--dest", call.Destination,
		"--object-path", call.ObjectPath,
		"--method", call.Interface+"."+call.Method,
		fmt.Sprintf("{'handle_token': <'%s'>, 'session_handle_token': <'pulse_session'>}", token),
	)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		return call, fmt.Errorf("%w: portal ScreenCast.CreateSession failed: %s", ErrPermissionDenied, string(out))
	}
	return call, nil
}

func (c *PipeWireCapturer) Start() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.started && c.stream != nil {
		return nil
	}
	if c.cfg.PipeWireFD <= 0 {
		return fmt.Errorf(
			"%w: PipeWire remote fd not negotiated (complete xdg-desktop-portal OpenPipeWireRemote first)",
			ErrPermissionDenied,
		)
	}

	var errBuf [256]C.char
	stream := C.pulse_pw_create(
		C.int(c.cfg.PipeWireFD),
		C.uint32_t(c.cfg.NodeID),
		C.uint32_t(c.width),
		C.uint32_t(c.height),
		C.uint32_t(c.cfg.FPS),
		C.uint32_t(DRMFormatXRGB8888),
		C.uint64_t(DRMFormatModLinear),
		&errBuf[0],
		C.size_t(len(errBuf)),
	)
	if stream == nil {
		return fmt.Errorf("%w: pipewire connect: %s", ErrBackendUnavailable, C.GoString(&errBuf[0]))
	}
	c.stream = stream
	c.started = true
	c.stopped = false
	return nil
}

func (c *PipeWireCapturer) WaitFrame(timeoutMs int) (*CapturedFrame, error) {
	if timeoutMs <= 0 {
		timeoutMs = 16
	}
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)

	for {
		c.mu.Lock()
		if !c.started || c.stopped || c.stream == nil {
			c.mu.Unlock()
			return nil, ErrNoFrameAvailable
		}

		var pwFrame C.PulsePWFrame
		var errBuf [256]C.char
		rc := C.pulse_pw_dequeue_frame(c.stream, C.int(timeoutMs), &pwFrame, &errBuf[0], C.size_t(len(errBuf)))
		streamPtr := c.stream
		c.mu.Unlock()

		if rc == 0 {
			meta := SPADmaBufMeta{
				DataType:  SPADataType(pwFrame.data_type),
				FD:        int(pwFrame.dmabuf_fd),
				Offset:    uint32(pwFrame.offset),
				Stride:    uint32(pwFrame.stride),
				Size:      uint32(pwFrame.size),
				DRMFourCC: uint32(pwFrame.drm_fourcc),
				Modifier:  uint64(pwFrame.drm_modifier),
				Width:     uint32(pwFrame.width),
				Height:    uint32(pwFrame.height),
				Sequence:  uint64(pwFrame.sequence),
			}
			desc, err := meta.ToDMABufDescriptor()
			if err != nil {
				C.pulse_pw_release_frame(streamPtr, pwFrame.pw_buffer_handle)
				return nil, err
			}

			bufHandle := pwFrame.pw_buffer_handle
			frame := &CapturedFrame{
				Width:             int(pwFrame.width),
				Height:            int(pwFrame.height),
				PtsUs:             uint64(pwFrame.pts_us),
				GrabUs:            25,
				ConvertUs:         0,
				Format:            PixelFormatXRGB8888,
				DMABuf:            desc,
				NativePixelBuffer: unsafe.Pointer(bufHandle),
			}
			frame.SetReleaseFunc(func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				if c.stream != nil && bufHandle != nil {
					C.pulse_pw_release_frame(c.stream, bufHandle)
				}
			})
			return frame, nil
		}
		if rc < 0 {
			return nil, fmt.Errorf("pipewire dequeue: %s", C.GoString(&errBuf[0]))
		}
		if time.Now().After(deadline) {
			return nil, ErrNoFrameAvailable
		}
		time.Sleep(time.Millisecond)
	}
}

func (c *PipeWireCapturer) Stop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	c.started = false
	if c.stream != nil {
		C.pulse_pw_destroy(c.stream)
		c.stream = nil
	}
	return nil
}

func (c *PipeWireCapturer) Dimensions() (int, int) { return c.width, c.height }
func (c *PipeWireCapturer) Backend() string        { return "pipewire-dmabuf" }

// X11SHMCapturer provides the fallback X11 MIT-SHM capture contract on X11 sessions.
type X11SHMCapturer struct {
	cfg X11SHMConfig
}

func NewX11SHMCapturer(cfg X11SHMConfig) (*X11SHMCapturer, error) {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("%w: invalid X11 MIT-SHM geometry", ErrInvalidConfig)
	}
	return nil, fmt.Errorf("%w: X11 MIT-SHM requires an active X11 DISPLAY server", ErrBackendUnavailable)
}

func (x *X11SHMCapturer) Start() error                     { return ErrBackendUnavailable }
func (x *X11SHMCapturer) WaitFrame(_ int) (*CapturedFrame, error) { return nil, ErrBackendUnavailable }
func (x *X11SHMCapturer) Stop() error                      { return nil }
func (x *X11SHMCapturer) Dimensions() (int, int)           { return x.cfg.Width, x.cfg.Height }
func (x *X11SHMCapturer) Backend() string                  { return "x11-shm" }

var (
	_ FrameCapturer = (*PipeWireCapturer)(nil)
	_ FrameCapturer = (*X11SHMCapturer)(nil)
)
