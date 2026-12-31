package main

import "fmt"

// NVENCEncoder is a cross-platform stub matching the exact FrameEncoder contract so
// Windows (DXGI -> NVENC) and Linux (CUDA/DMA-BUF -> NVENC) hardware encoders can plug
// directly into Pulse v8 GPU broadcaster without changing protocol, flow control, or server code.
type NVENCEncoder struct {
	cfg EncoderConfig
}

func NewNVENCEncoder(cfg EncoderConfig) (*NVENCEncoder, error) {
	return nil, fmt.Errorf("%w: NVENC hardware encoder stub (plug in nvEncodeAPI for Windows DXGI / Linux CUDA)", ErrBackendUnavailable)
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

func (e *NVENCEncoder) Backend() string   { return "nvenc-stub" }
func (e *NVENCEncoder) UsingHardware() bool { return false }
func (e *NVENCEncoder) Close() error      { return nil }

// VAAPIEncoder is a cross-platform stub matching FrameEncoder for Linux VA-API / Intel QSV / AMD VCN.
type VAAPIEncoder struct {
	cfg EncoderConfig
}

func NewVAAPIEncoder(cfg EncoderConfig) (*VAAPIEncoder, error) {
	return nil, fmt.Errorf("%w: VAAPI hardware encoder stub (plug in libva DRM prime zero-copy for Linux)", ErrBackendUnavailable)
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

func (e *VAAPIEncoder) Backend() string   { return "vaapi-stub" }
func (e *VAAPIEncoder) UsingHardware() bool { return false }
func (e *VAAPIEncoder) Close() error      { return nil }

var (
	_ FrameEncoder = (*NVENCEncoder)(nil)
	_ FrameEncoder = (*VAAPIEncoder)(nil)
)
