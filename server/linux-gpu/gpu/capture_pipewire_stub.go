//go:build !linux || !cgo

package gpu

import "fmt"

// PipeWireCapturer is a cross-platform stub matching FrameCapturer outside Linux+cgo.
type PipeWireCapturer struct {
	cfg PipeWireCaptureConfig
}

// NewPipeWireCapturer returns ErrBackendUnavailable on non-Linux or CGO_ENABLED=0 builds.
func NewPipeWireCapturer(cfg PipeWireCaptureConfig) (*PipeWireCapturer, error) {
	_ = cfg.Normalize()
	return nil, fmt.Errorf(
		"%w: Wayland PipeWire DMA-BUF capture requires Linux with cgo and libpipewire-0.3.so.0",
		ErrBackendUnavailable,
	)
}

func (c *PipeWireCapturer) Start() error                          { return ErrBackendUnavailable }
func (c *PipeWireCapturer) WaitFrame(_ int) (*CapturedFrame, error) { return nil, ErrBackendUnavailable }
func (c *PipeWireCapturer) Stop() error                           { return nil }
func (c *PipeWireCapturer) Dimensions() (int, int)                { return c.cfg.Width, c.cfg.Height }
func (c *PipeWireCapturer) Backend() string                       { return "pipewire-dmabuf-stub" }

// X11SHMCapturer is a cross-platform stub matching the X11 MIT-SHM fallback capture contract.
type X11SHMCapturer struct {
	cfg X11SHMConfig
}

func NewX11SHMCapturer(cfg X11SHMConfig) (*X11SHMCapturer, error) {
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, fmt.Errorf("%w: invalid X11 MIT-SHM geometry", ErrInvalidConfig)
	}
	return nil, fmt.Errorf("%w: X11 MIT-SHM capture requires Linux X11 runtime", ErrBackendUnavailable)
}

func (x *X11SHMCapturer) Start() error                          { return ErrBackendUnavailable }
func (x *X11SHMCapturer) WaitFrame(_ int) (*CapturedFrame, error) { return nil, ErrBackendUnavailable }
func (x *X11SHMCapturer) Stop() error                           { return nil }
func (x *X11SHMCapturer) Dimensions() (int, int)                { return x.cfg.Width, x.cfg.Height }
func (x *X11SHMCapturer) Backend() string                       { return "x11-shm-stub" }

var (
	_ FrameCapturer = (*PipeWireCapturer)(nil)
	_ FrameCapturer = (*X11SHMCapturer)(nil)
)
