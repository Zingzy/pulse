package gpu

import "fmt"

// libva 2.x ABI constants (zero compile-time libva header dependency).
const (
	VAProfileH264Main    int32 = 6
	VAProfileH264High    int32 = 7
	VAProfileHEVCMain    int32 = 17
	VAProfileHEVCMain10  int32 = 18
	VAProfileHEVCMain444 int32 = 26

	VAEntrypointEncSlice   int32 = 6
	VAEntrypointEncSliceLP int32 = 8

	VARTFormatYUV420 uint32 = 0x00000001
	VARTFormatYUV444 uint32 = 0x00000004
	VARTFormatRGB32  uint32 = 0x00020000

	VARateControlCQP uint32 = 0x00000001
	VARateControlCBR uint32 = 0x00000002
	VARateControlVBR uint32 = 0x00000004

	VASurfaceAttribPixelFormat              int32  = 1
	VASurfaceAttribMemoryType               int32  = 4
	VASurfaceAttribExternalBufferDescriptor int32  = 5
	VASurfaceAttribMemTypeDRMPrime2         uint32 = 0x40000000

	VAFourCCNV12 uint32 = 'N' | 'V'<<8 | '1'<<16 | '2'<<24
	VAFourCCBGRA uint32 = 'B' | 'G'<<8 | 'R'<<16 | 'A'<<24
	VAFourCCBGRX uint32 = 'B' | 'G'<<8 | 'R'<<16 | 'X'<<24
	VAFourCC444P uint32 = '4' | '4'<<8 | '4'<<16 | 'P'<<24
)

// VADRMPrimeObject mirrors VADRMPRIMESurfaceDescriptor.objects[i] from libva va_drmcommon.h.
type VADRMPrimeObject struct {
	FD                int32
	Size              uint32
	DRMFormatModifier uint64
}

// VADRMPrimeLayer mirrors VADRMPRIMESurfaceDescriptor.layers[i] from libva va_drmcommon.h.
type VADRMPrimeLayer struct {
	DRMFormat   uint32
	NumPlanes   uint32
	ObjectIndex [4]uint32
	Offset      [4]uint32
	Pitch       [4]uint32
}

// VADRMPRIMESurfaceDescriptor is the exact Go mirror of libva's DRM PRIME v2 zero-copy descriptor.
type VADRMPRIMESurfaceDescriptor struct {
	FourCC     uint32
	Width      uint32
	Height     uint32
	NumObjects uint32
	Objects    [4]VADRMPrimeObject
	NumLayers  uint32
	Layers     [4]VADRMPrimeLayer
}

// DRMFourCCToVAFourCC translates a Linux DRM fourcc to the matching VA-API surface fourcc.
func DRMFourCCToVAFourCC(drmFourCC uint32) uint32 {
	switch drmFourCC {
	case DRMFormatNV12:
		return VAFourCCNV12
	case DRMFormatARGB8888:
		return VAFourCCBGRA
	case DRMFormatXRGB8888:
		return VAFourCCBGRX
	case DRMFormatYUV444:
		return VAFourCC444P
	default:
		return drmFourCC
	}
}

// PackDRMPrime2Descriptor packs a PipeWire/KMS DMABufDescriptor into a libva
// VA_SURFACE_ATTRIB_MEM_TYPE_DRM_PRIME_2 descriptor, deduplicating shared GEM object fds
// across multi-planar surfaces (e.g., NV12 Y+UV or planar YUV444 backed by one prime fd).
func PackDRMPrime2Descriptor(in *DMABufDescriptor) (VADRMPRIMESurfaceDescriptor, error) {
	if err := in.Validate(); err != nil {
		return VADRMPRIMESurfaceDescriptor{}, err
	}

	out := VADRMPRIMESurfaceDescriptor{
		FourCC:    DRMFourCCToVAFourCC(in.DRMFourCC),
		Width:     in.Width,
		Height:    in.Height,
		NumLayers: 1,
	}

	layer := VADRMPrimeLayer{
		DRMFormat: in.DRMFourCC,
		NumPlanes: uint32(len(in.Planes)),
	}

	fdToObj := make(map[int]uint32, len(in.Planes))
	for i, plane := range in.Planes {
		objIdx, exists := fdToObj[plane.FD]
		if !exists {
			if out.NumObjects >= 4 {
				return VADRMPRIMESurfaceDescriptor{}, fmt.Errorf("%w: DRM PRIME v2 supports at most 4 objects", ErrInvalidConfig)
			}
			objIdx = out.NumObjects
			out.NumObjects++
			fdToObj[plane.FD] = objIdx

			mod := plane.Modifier
			if mod == 0 && in.Modifier != 0 {
				mod = in.Modifier
			}
			size := plane.Size
			if size == 0 {
				size = estimatePlaneSize(in.DRMFourCC, i, plane.Stride, in.Height)
			}
			out.Objects[objIdx] = VADRMPrimeObject{
				FD:                int32(plane.FD),
				Size:              size,
				DRMFormatModifier: mod,
			}
		} else {
			// Accumulate backing GEM object size when multiple planes share one fd.
			planeEnd := plane.Offset + plane.Size
			if plane.Size == 0 {
				planeEnd = plane.Offset + estimatePlaneSize(in.DRMFourCC, i, plane.Stride, in.Height)
			}
			if planeEnd > out.Objects[objIdx].Size {
				out.Objects[objIdx].Size = planeEnd
			}
		}

		layer.ObjectIndex[i] = objIdx
		layer.Offset[i] = plane.Offset
		layer.Pitch[i] = plane.Stride
	}

	out.Layers[0] = layer
	return out, nil
}

func estimatePlaneSize(fourcc uint32, planeIdx int, stride, height uint32) uint32 {
	if fourcc == DRMFormatNV12 && planeIdx == 1 {
		return stride * ((height + 1) / 2)
	}
	return stride * height
}

// SelectVAAPIEntrypoint chooses the preferred hardware encode entrypoint from a driver's
// vaQueryConfigEntrypoints list (preferring low-power fixed-function EncSliceLP when enabled).
func SelectVAAPIEntrypoint(supported []int32, preferLowPower bool) (int32, bool) {
	hasLP := false
	hasSlice := false
	for _, ep := range supported {
		if ep == VAEntrypointEncSliceLP {
			hasLP = true
		}
		if ep == VAEntrypointEncSlice {
			hasSlice = true
		}
	}
	if preferLowPower && hasLP {
		return VAEntrypointEncSliceLP, true
	}
	if hasSlice {
		return VAEntrypointEncSlice, true
	}
	if hasLP {
		return VAEntrypointEncSliceLP, true
	}
	return 0, false
}

// VAAPIEncodePlan captures the validated VA-API low-delay zero-B-frame encode configuration.
type VAAPIEncodePlan struct {
	DRMRenderNode  string
	Profile        int32
	PreferLowPower bool
	RTFormat       uint32
	RateControl    uint32
	Width          uint32
	Height         uint32
	FPS            uint32
	BitrateBps     uint32
	IPPeriod       uint32 // 1 = zero B-frames (low-delay IPPP...)
	IntraPeriod    uint32
	ZeroCopyDMABuf bool
}

// BuildVAAPIEncodePlan validates EncoderConfig and produces a zero-B-frame VA-API plan.
func BuildVAAPIEncodePlan(cfg EncoderConfig) (VAAPIEncodePlan, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return VAAPIEncodePlan{}, err
	}

	profile := VAProfileH264High
	rtFmt := VARTFormatYUV420
	if norm.Codec == CodecTypeHEVC {
		if norm.Chroma == Chroma444 {
			profile = VAProfileHEVCMain444
			rtFmt = VARTFormatYUV444
		} else {
			profile = VAProfileHEVCMain
		}
	}

	return VAAPIEncodePlan{
		DRMRenderNode:  norm.DRMRenderNode,
		Profile:        profile,
		PreferLowPower: norm.PreferLowPower,
		RTFormat:       rtFmt,
		RateControl:    VARateControlCBR,
		Width:          uint32(norm.Width),
		Height:         uint32(norm.Height),
		FPS:            uint32(norm.FPS),
		BitrateBps:     uint32(norm.BitrateKbps) * 1000,
		IPPeriod:       1,
		IntraPeriod:    uint32(norm.IntraRefreshPeriod),
		ZeroCopyDMABuf: norm.ZeroCopyDMABuf,
	}, nil
}
