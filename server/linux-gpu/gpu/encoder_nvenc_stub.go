//go:build !linux || !cgo

package gpu

import "fmt"

// NVENCEncoder is a cross-platform stub implementing VideoEncoder on non-Linux or CGO_ENABLED=0 builds.
type NVENCEncoder struct {
	cfg EncoderConfig
}

// NewNVENCEncoder validates config and returns ErrBackendUnavailable outside Linux+cgo.
func NewNVENCEncoder(cfg EncoderConfig) (*NVENCEncoder, error) {
	if _, err := BuildNVENCProfilePlan(cfg); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%w: NVENC v12 requires Linux with cgo and libnvidia-encode.so.1", ErrBackendUnavailable)
}

func (e *NVENCEncoder) Encode(_ *CapturedFrame, _ bool) (*EncodedFrame, error) {
	return nil, ErrBackendUnavailable
}

func (e *NVENCEncoder) UpdateRate(_ int, _ float32) error {
	return ErrBackendUnavailable
}

func (e *NVENCEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(e.cfg.Codec, e.cfg.Chroma, e.cfg.Width, e.cfg.Height, e.cfg.FPS)
}

func (e *NVENCEncoder) Backend() string     { return "linux-nvenc-stub" }
func (e *NVENCEncoder) UsingHardware() bool { return false }
func (e *NVENCEncoder) Close() error        { return nil }

var _ VideoEncoder = (*NVENCEncoder)(nil)
