package gpu

import (
	"errors"
	"fmt"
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

// PixelFormat identifies the surface memory layout carried by a CapturedFrame.
type PixelFormat string

const (
	PixelFormatUnknown  PixelFormat = ""
	PixelFormatBGRA     PixelFormat = "bgra"
	PixelFormatXRGB8888 PixelFormat = "xrgb8888"
	PixelFormatABGR8888 PixelFormat = "abgr8888"
	PixelFormatNV12     PixelFormat = "nv12"
	PixelFormatYUV444   PixelFormat = "yuv444"
)

// Standard Linux DRM fourcc codes and format modifiers used by PipeWire DMA-BUF, VAAPI, and NVENC.
const (
	DRMFormatXRGB8888 uint32 = 'X' | 'R'<<8 | '2'<<16 | '4'<<24
	DRMFormatARGB8888 uint32 = 'A' | 'R'<<8 | '2'<<16 | '4'<<24
	DRMFormatXBGR8888 uint32 = 'X' | 'B'<<8 | '2'<<16 | '4'<<24
	DRMFormatABGR8888 uint32 = 'A' | 'B'<<8 | '2'<<16 | '4'<<24
	DRMFormatNV12     uint32 = 'N' | 'V'<<8 | '1'<<16 | '2'<<24
	DRMFormatYUV444   uint32 = 'Y' | 'U'<<8 | '2'<<16 | '4'<<24
	DRMFormatP010     uint32 = 'P' | '0'<<8 | '1'<<16 | '0'<<24

	DRMFormatModLinear  uint64 = 0x0000000000000000
	DRMFormatModInvalid uint64 = 0x00ffffffffffffff
)

// FormatDRMFourCC formats a little-endian DRM fourcc into its 4-character printable representation.
func FormatDRMFourCC(fourcc uint32) string {
	b := [4]byte{
		byte(fourcc),
		byte(fourcc >> 8),
		byte(fourcc >> 16),
		byte(fourcc >> 24),
	}
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			b[i] = '?'
		}
	}
	return string(b[:])
}

// DMABufPlane describes a single memory plane of an exported Linux DMA-BUF surface.
type DMABufPlane struct {
	FD       int
	Offset   uint32
	Stride   uint32
	Size     uint32
	Modifier uint64
}

// DMABufDescriptor carries zero-copy Linux DMA-BUF prime file descriptors and layout metadata
// exported from PipeWire (Wayland) or KMS/EGL and imported directly by VAAPI or NVENC/CUDA.
type DMABufDescriptor struct {
	Width      uint32
	Height     uint32
	DRMFourCC  uint32
	Modifier   uint64
	Planes     []DMABufPlane
	ColorSpace string
	Sequence   uint64
}

// Validate checks that a DMA-BUF descriptor has valid dimensions, fourcc, and plane metadata.
func (d *DMABufDescriptor) Validate() error {
	if d == nil {
		return fmt.Errorf("%w: nil DMA-BUF descriptor", ErrInvalidConfig)
	}
	if d.Width == 0 || d.Height == 0 {
		return fmt.Errorf("%w: invalid DMA-BUF dimensions %dx%d", ErrInvalidConfig, d.Width, d.Height)
	}
	if d.DRMFourCC == 0 {
		return fmt.Errorf("%w: missing DRM fourcc", ErrInvalidConfig)
	}
	if len(d.Planes) == 0 || len(d.Planes) > 4 {
		return fmt.Errorf("%w: invalid DMA-BUF plane count %d", ErrInvalidConfig, len(d.Planes))
	}
	for i, p := range d.Planes {
		if p.FD < 0 {
			return fmt.Errorf("%w: plane %d has negative fd %d", ErrInvalidConfig, i, p.FD)
		}
		if p.Stride == 0 {
			return fmt.Errorf("%w: plane %d has zero stride", ErrInvalidConfig, i)
		}
	}
	return nil
}

// EncoderConfig configures a hardware VideoEncoder.
// Core fields match pulse-v8-gpu/interfaces.go exactly; Linux fields tune NVENC/VAAPI zero-copy paths.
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

	// Linux hardware encoder tuning options (safe zero-value defaults).
	IntraRefreshPeriod int
	IntraRefreshCount  int
	DRMRenderNode      string
	PreferLowPower     bool
	ZeroCopyDMABuf     bool
}

// Normalize fills zero-value fields with Pulse low-latency defaults and validates bounds.
func (c EncoderConfig) Normalize() (EncoderConfig, error) {
	out := c
	if out.Width <= 0 || out.Height <= 0 {
		return EncoderConfig{}, fmt.Errorf("%w: invalid dimensions %dx%d", ErrInvalidConfig, out.Width, out.Height)
	}
	if out.Width > 8192 || out.Height > 4320 {
		return EncoderConfig{}, fmt.Errorf("%w: dimensions %dx%d exceed 8K limit", ErrInvalidConfig, out.Width, out.Height)
	}
	if out.FPS <= 0 {
		out.FPS = 60
	}
	if out.Codec == "" {
		out.Codec = CodecTypeH264
	}
	if out.Codec != CodecTypeH264 && out.Codec != CodecTypeHEVC {
		return EncoderConfig{}, fmt.Errorf("%w: unsupported codec %q", ErrInvalidConfig, out.Codec)
	}
	if out.Chroma == "" {
		out.Chroma = Chroma444
	}
	if out.Chroma != Chroma420 && out.Chroma != Chroma444 {
		return EncoderConfig{}, fmt.Errorf("%w: unsupported chroma mode %q", ErrInvalidConfig, out.Chroma)
	}
	if out.BitrateKbps <= 0 {
		out.BitrateKbps = DefaultBitrateKbps
	}
	if out.MaxBitrateKbps < out.BitrateKbps {
		out.MaxBitrateKbps = out.BitrateKbps
	}
	if out.BaseCRF <= 0 {
		out.BaseCRF = DefaultBaseCRF
	}
	if out.IntraRefreshPeriod <= 0 {
		out.IntraRefreshPeriod = out.FPS * 2
	}
	if out.IntraRefreshCount <= 0 {
		out.IntraRefreshCount = 15
	}
	if out.IntraRefreshCount > out.IntraRefreshPeriod {
		out.IntraRefreshCount = out.IntraRefreshPeriod
	}
	if out.DRMRenderNode == "" {
		out.DRMRenderNode = "/dev/dri/renderD128"
	}
	return out, nil
}

// CapturedFrame carries either a zero-copy native GPU surface handle (Linux DMA-BUF descriptor
// or native pointer) or a host memory fallback buffer (BGRA, NV12, or planar YUV444).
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

	// Linux zero-copy and planar host extensions.
	Format       PixelFormat
	DMABuf       *DMABufDescriptor
	NV12Y        []byte
	NV12UV       []byte
	YUV444Planes [3][]byte

	releaseFn func()
	released  atomic.Bool
}

// SetReleaseFunc attaches a once-only release callback invoked by Release().
func (f *CapturedFrame) SetReleaseFunc(fn func()) {
	if f == nil {
		return
	}
	f.releaseFn = fn
}

// IsZeroCopyDMABuf reports whether this frame carries an imported DMA-BUF descriptor without host pixels.
func (f *CapturedFrame) IsZeroCopyDMABuf() bool {
	return f != nil && f.DMABuf != nil && len(f.DMABuf.Planes) > 0
}

// Release releases any retained native GPU surface or PipeWire buffer exactly once.
func (f *CapturedFrame) Release() {
	if f == nil {
		return
	}
	if f.released.CompareAndSwap(false, true) && f.releaseFn != nil {
		f.releaseFn()
		f.NativePixelBuffer = nil
		f.DMABuf = nil
	}
}

// Released reports whether Release() has already been called.
func (f *CapturedFrame) Released() bool {
	return f != nil && f.released.Load()
}

// EncodedFrame holds a single Annex-B encoded access unit ready for wire 0x06 framing.
type EncodedFrame struct {
	Data         []byte
	IsKeyframe   bool
	Is444        bool
	IsHEVC       bool
	EncodeUs     uint32
	EffectiveCRF float32
	BitrateKbps  int
	PtsUs        uint64
	IntraRefresh bool
}

// VideoEncoder is the cross-platform hardware video encoder contract matching
// pulse-v8-gpu's FrameEncoder interface method-for-method.
type VideoEncoder interface {
	Encode(frame *CapturedFrame, forceIDR bool) (*EncodedFrame, error)
	UpdateRate(bitrateKbps int, quality float32) error
	CodecInfo() (codec string, profile string)
	Backend() string
	UsingHardware() bool
	Close() error
}

// FrameEncoder aliases VideoEncoder for drop-in compatibility with pulse-v8-gpu.
type FrameEncoder = VideoEncoder

// FrameCapturer is the cross-platform screen capture contract matching pulse-v8-gpu/interfaces.go.
type FrameCapturer interface {
	Start() error
	WaitFrame(timeoutMs int) (*CapturedFrame, error)
	Stop() error
	Dimensions() (int, int)
	Backend() string
}

var (
	ErrNoFrameAvailable   = errors.New("pulse-linux-gpu: no new frame within timeout")
	ErrBackendUnavailable = errors.New("pulse-linux-gpu: hardware backend not available on this platform")
	ErrEncoderClosed      = errors.New("pulse-linux-gpu: encoder is closed")
	ErrPermissionDenied   = errors.New("pulse-linux-gpu: screen capture permission not granted")
	ErrInvalidConfig      = errors.New("pulse-linux-gpu: invalid encoder or capture configuration")
	ErrDMABufUnsupported  = errors.New("pulse-linux-gpu: zero-copy DMA-BUF surface unsupported")
)
