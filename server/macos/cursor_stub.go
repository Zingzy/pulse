//go:build !darwin || !cgo

package main

type noopCursorProvider struct{}

func (noopCursorProvider) Available() bool                    { return false }
func (noopCursorProvider) Capture() (CursorSample, bool, error) { return CursorSample{}, false, nil }
func (noopCursorProvider) Close() error                       { return nil }

// NewPlatformCursorProvider returns a deterministic synthetic cursor provider in --demo mode
// and an unavailable stub on non-darwin builds.
func NewPlatformCursorProvider(demo bool) CursorProvider {
	if demo {
		return NewDemoCursorProvider()
	}
	return noopCursorProvider{}
}

// NewCursorPlane returns an unavailable cursor plane stub on non-darwin builds.
func NewCursorPlane() *CursorPlane {
	return NewCursorPlaneWithProvider(noopCursorProvider{})
}

func renderSyntheticDarwinCursorForTest(
	_, _ int,
	_, _, _, _ float64,
	_, _, _, _ uint8,
) (CursorSample, bool) {
	return CursorSample{}, false
}
