package main

import "fmt"

// DXGICapturer is a cross-platform stub matching the exact FrameCapturer contract so
// Windows DXGI Desktop Duplication (IDXGIOutputDuplication -> ID3D11Texture2D zero-copy)
// plugs directly into Pulse v8 GPU broadcaster alongside NVENCEncoder.
type DXGICapturer struct {
	width  int
	height int
	fps    int
}

func NewDXGICapturer(width, height, fps int) (*DXGICapturer, error) {
	return nil, fmt.Errorf("%w: DXGI Desktop Duplication stub (Windows only)", ErrBackendUnavailable)
}

func (c *DXGICapturer) Start() error {
	return ErrBackendUnavailable
}

func (c *DXGICapturer) WaitFrame(_ int) (*CapturedFrame, error) {
	return nil, ErrBackendUnavailable
}

func (c *DXGICapturer) Stop() error {
	return nil
}

func (c *DXGICapturer) Dimensions() (int, int) {
	return c.width, c.height
}

func (c *DXGICapturer) Backend() string {
	return "dxgi-stub"
}

// WinInputInjector is a cross-platform stub matching InputInjector for Windows SendInput().
type WinInputInjector struct{}

func NewWinInputInjector() *WinInputInjector { return &WinInputInjector{} }

func (w *WinInputInjector) Move(_, _ float64)                       {}
func (w *WinInputInjector) Button(_ byte, _ bool, _, _ float64)     {}
func (w *WinInputInjector) Wheel(_, _ int)                          {}
func (w *WinInputInjector) WheelPixels(_ bool, _, _, _, _ float64)  {}
func (w *WinInputInjector) Key(_ uint32, _ bool)                    {}
func (w *WinInputInjector) Paste(_ string)                          {}
func (w *WinInputInjector) ReleaseAll()                             {}
func (w *WinInputInjector) Close()                                  {}

// NoopInputInjector safely ignores input events (used in -demo and unit tests).
type NoopInputInjector struct{}

func (n *NoopInputInjector) Move(_, _ float64)                      {}
func (n *NoopInputInjector) Button(_ byte, _ bool, _, _ float64)    {}
func (n *NoopInputInjector) Wheel(_, _ int)                         {}
func (n *NoopInputInjector) WheelPixels(_ bool, _, _, _, _ float64) {}
func (n *NoopInputInjector) Key(_ uint32, _ bool)                   {}
func (n *NoopInputInjector) Paste(_ string)                         {}
func (n *NoopInputInjector) ReleaseAll()                            {}
func (n *NoopInputInjector) Close()                                 {}

var (
	_ FrameCapturer = (*DXGICapturer)(nil)
	_ InputInjector = (*WinInputInjector)(nil)
	_ InputInjector = (*NoopInputInjector)(nil)
)
