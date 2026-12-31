package main

import (
	"errors"
	"sync/atomic"
	"unsafe"
)

// FrameCodec identifies the hardware video codec emitted as Annex-B over wire 0x06.
type FrameCodec string

const (
	CodecTypeH264 FrameCodec = "h264"
	CodecTypeHEVC FrameCodec = "hevc"
)

// ChromaMode selects 4:2:0 (NV12 zero-copy) or 4:4:4 (full-resolution chroma) hardware encoding.
type ChromaMode string

const (
	Chroma420 ChromaMode = "420"
	Chroma444 ChromaMode = "444"
)

// EncoderConfig configures a platform hardware FrameEncoder.
type EncoderConfig struct {
	Width          int
	Height         int
	FPS            int
	Codec          FrameCodec
	Chroma         ChromaMode
	BitrateKbps    int
	MaxBitrateKbps int
	BaseCRF        float32
	LowLatency     bool
}

// CapturedFrame carries either a zero-copy native GPU surface handle (e.g. a retained
// CVPixelBufferRef on macOS or ID3D11Texture2D on Windows) or a host BGRA fallback buffer.
// Callers must always invoke Release() once encoding completes.
type CapturedFrame struct {
	Width             int
	Height            int
	PtsUs             uint64
	GrabUs            uint32
	ConvertUs         uint32
	DirtyPct          float32
	DirtyRects        int
	HasDirty          bool
	NativePixelBuffer unsafe.Pointer
	BGRA              []byte
	Stride            int

	releaseFn func()
	released  atomic.Bool
}

// Release releases any retained native GPU pixel buffer exactly once.
func (f *CapturedFrame) Release() {
	if f == nil {
		return
	}
	if f.released.CompareAndSwap(false, true) && f.releaseFn != nil {
		f.releaseFn()
		f.NativePixelBuffer = nil
	}
}

// EncodedFrame holds a single Annex-B encoded access unit ready for wire 0x06 framing.
type EncodedFrame struct {
	Data         []byte
	IsKeyframe   bool
	Is444        bool
	EncodeUs     uint32
	EffectiveCRF float32
	BitrateKbps  int
	PtsUs        uint64
}

// FrameEncoder is the cross-platform hardware video encoder contract implemented by
// macOS VideoToolbox today and pluggable for Windows NVENC / Linux VAAPI+NVENC.
type FrameEncoder interface {
	Encode(frame *CapturedFrame, forceIDR bool) (*EncodedFrame, error)
	UpdateRate(bitrateKbps int, quality float32) error
	CodecInfo() (codec string, profile string)
	Backend() string
	UsingHardware() bool
	Close() error
}

// FrameCapturer is the cross-platform screen capture contract implemented by
// macOS ScreenCaptureKit, synthetic demo CVPixelBuffer, and pluggable for Windows DXGI.
type FrameCapturer interface {
	Start() error
	WaitFrame(timeoutMs int) (*CapturedFrame, error)
	Stop() error
	Dimensions() (int, int)
	Backend() string
}

// ResizeableCapturer is optionally implemented by capturers that can dynamically switch
// output resolution (e.g. DemoCapturer under --adaptive-scale) without GPU downscaling.
type ResizeableCapturer interface {
	SetTargetSize(w, h int) error
}

// GPUFrameScaler performs zero-copy GPU downscaling / color-space conversion into a pooled
// native pixel buffer when adaptive motion scale steps down a fixed-size capturer.
type GPUFrameScaler interface {
	Scale(src *CapturedFrame) (*CapturedFrame, error)
	Close()
}

// InputInjector translates Pulse v8 wire input events into OS native HID events.
type InputInjector interface {
	Move(nx, ny float64)
	Button(button byte, down bool, nx, ny float64)
	Wheel(dx, dy int)
	WheelPixels(hasPos bool, nx, ny, dx, dy float64)
	Key(keysym uint32, down bool)
	Paste(text string)
	ReleaseAll()
	Close()
}

var (
	ErrNoFrameAvailable   = errors.New("pulse-v8-gpu: no new frame within timeout")
	ErrBackendUnavailable = errors.New("pulse-v8-gpu: hardware backend not available on this platform")
	ErrEncoderClosed      = errors.New("pulse-v8-gpu: encoder is closed")
	ErrPermissionDenied   = errors.New("pulse-v8-gpu: screen capture permission not granted")
)
