//go:build !linux || !cgo

package gpu

import "fmt"

// VAAPIEncoder is a cross-platform stub implementing VideoEncoder on non-Linux or CGO_ENABLED=0 builds.
type VAAPIEncoder struct {
	cfg EncoderConfig
}

// NewVAAPIEncoder validates config and returns ErrBackendUnavailable outside Linux+cgo.
func NewVAAPIEncoder(cfg EncoderConfig) (*VAAPIEncoder, error) {
	if _, err := BuildVAAPIEncodePlan(cfg); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: VAAPI DRM_PRIME_2 requires Linux with cgo and libva.so.2 + libva-drm.so.2", ErrBackendUnavailable)
}

func (e *VAAPIEncoder) Encode(_ *CapturedFrame, _ bool) (*EncodedFrame, error) {
	return nil, ErrBackendUnavailable
}

func (e *VAAPIEncoder) UpdateRate(_ int, _ float32) error {
	return ErrBackendUnavailable
}

func (e *VAAPIEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(e.cfg.Codec, e.cfg.Chroma, e.cfg.Width, e.cfg.Height, e.cfg.FPS)
}

func (e *VAAPIEncoder) Backend() string     { return "linux-vaapi-stub" }
func (e *VAAPIEncoder) UsingHardware() bool { return false }
func (e *VAAPIEncoder) Close() error        { return nil }

var _ VideoEncoder = (*VAAPIEncoder)(nil)
