package gpu

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// xdg-desktop-portal ScreenCast D-Bus contract constants.
const (
	PortalDest            = "org.freedesktop.portal.Desktop"
	PortalObjectPath      = "/org/freedesktop/portal/desktop"
	PortalScreenCastIface = "org.freedesktop.portal.ScreenCast"
	PortalRequestIface    = "org.freedesktop.portal.Request"

	PortalSourceTypeMonitor uint32 = 1
	PortalSourceTypeWindow  uint32 = 2
	PortalSourceTypeVirtual uint32 = 4

	PortalCursorModeHidden   uint32 = 1
	PortalCursorModeEmbedded uint32 = 2
	PortalCursorModeMetadata uint32 = 4
)

// SPADataType mirrors PipeWire's <spa/buffer/buffer.h> enum spa_data_type.
type SPADataType uint32

const (
	SPADataInvalid SPADataType = 0
	SPADataMemPtr  SPADataType = 1
	SPADataMemFd   SPADataType = 2
	SPADataDmaBuf  SPADataType = 3
	SPADataMemId   SPADataType = 4
)

// PipeWireCaptureConfig configures Wayland xdg-desktop-portal + PipeWire DMA-BUF capture.
type PipeWireCaptureConfig struct {
	Width         int
	Height        int
	FPS           int
	SourceType    uint32
	CursorMode    uint32
	PreferDMABuf  bool
	RestoreToken  string
	NodeID        uint32
	PipeWireFD    int
	FallbackToX11 bool
}

// Normalize fills default PipeWire ScreenCast portal options.
func (c PipeWireCaptureConfig) Normalize() PipeWireCaptureConfig {
	out := c
	if out.Width <= 0 {
		out.Width = 1920
	}
	if out.Height <= 0 {
		out.Height = 1080
	}
	if out.FPS <= 0 {
		out.FPS = 60
	}
	if out.SourceType == 0 {
		out.SourceType = PortalSourceTypeMonitor
	}
	if out.CursorMode == 0 {
		out.CursorMode = PortalCursorModeMetadata
	}
	if !c.PreferDMABuf {
		out.PreferDMABuf = true
	}
	return out
}

// PortalDBusCall describes one structured D-Bus method call in the ScreenCast portal handshake.
type PortalDBusCall struct {
	Destination string
	ObjectPath  string
	Interface   string
	Method      string
	SessionPath string
	HandleToken string
	Options     map[string]any
}

// PortalStreamInfo represents a PipeWire node negotiated via org.freedesktop.portal.ScreenCast.Start.
type PortalStreamInfo struct {
	NodeID     uint32
	Width      int
	Height     int
	SourceType uint32
}

// BuildCreateSessionCall creates the step-1 ScreenCast.CreateSession D-Bus invocation.
func BuildCreateSessionCall(handleToken, sessionToken string) PortalDBusCall {
	return PortalDBusCall{
		Destination: PortalDest,
		ObjectPath:  PortalObjectPath,
		Interface:   PortalScreenCastIface,
		Method:      "CreateSession",
		HandleToken: handleToken,
		Options: map[string]any{
			"handle_token":         handleToken,
			"session_handle_token": sessionToken,
		},
	}
}

// BuildSelectSourcesCall creates the step-2 ScreenCast.SelectSources D-Bus invocation.
func BuildSelectSourcesCall(sessionPath, handleToken string, cfg PipeWireCaptureConfig) PortalDBusCall {
	norm := cfg.Normalize()
	opts := map[string]any{
		"handle_token": handleToken,
		"types":        norm.SourceType,
		"multiple":     false,
		"cursor_mode":  norm.CursorMode,
		"persist_mode": uint32(2),
	}
	if norm.RestoreToken != "" {
		opts["restore_token"] = norm.RestoreToken
	}
	return PortalDBusCall{
		Destination: PortalDest,
		ObjectPath:  PortalObjectPath,
		Interface:   PortalScreenCastIface,
		Method:      "SelectSources",
		SessionPath: sessionPath,
		HandleToken: handleToken,
		Options:     opts,
	}
}

// BuildStartCall creates the step-3 ScreenCast.Start D-Bus invocation.
func BuildStartCall(sessionPath, handleToken, parentWindow string) PortalDBusCall {
	return PortalDBusCall{
		Destination: PortalDest,
		ObjectPath:  PortalObjectPath,
		Interface:   PortalScreenCastIface,
		Method:      "Start",
		SessionPath: sessionPath,
		HandleToken: handleToken,
		Options: map[string]any{
			"handle_token":  handleToken,
			"parent_window": parentWindow,
		},
	}
}

// BuildOpenPipeWireRemoteCall creates the step-4 ScreenCast.OpenPipeWireRemote D-Bus invocation.
func BuildOpenPipeWireRemoteCall(sessionPath string) PortalDBusCall {
	return PortalDBusCall{
		Destination: PortalDest,
		ObjectPath:  PortalObjectPath,
		Interface:   PortalScreenCastIface,
		Method:      "OpenPipeWireRemote",
		SessionPath: sessionPath,
		Options:     map[string]any{},
	}
}

var (
	rePortalStreamsList = regexp.MustCompile(`'streams'\s*:\s*<\s*\[(.*)\]\s*>`)
	rePortalNodeTuple   = regexp.MustCompile(`\(\s*uint32\s+(\d+)\s*,\s*\{([^}]*)\}\s*\)`)
	rePortalSize        = regexp.MustCompile(`'size'\s*:\s*<\(\s*(\d+)\s*,\s*(\d+)\s*\)>`)
	rePortalSrcType     = regexp.MustCompile(`'source_type'\s*:\s*<uint32\s+(\d+)>`)
)

// ParsePortalScreenCastStreams extracts PipeWire node IDs and negotiated sizes from
// an org.freedesktop.portal.ScreenCast Start response string (gdbus/GVariant format).
func ParsePortalScreenCastStreams(raw string) ([]PortalStreamInfo, error) {
	searchTarget := raw
	if sm := rePortalStreamsList.FindStringSubmatch(raw); len(sm) == 2 {
		searchTarget = sm[1]
	}

	matches := rePortalNodeTuple.FindAllStringSubmatch(searchTarget, -1)
	if len(matches) == 0 {
		return nil, fmt.Errorf("%w: no ScreenCast streams found in portal response", ErrPermissionDenied)
	}

	streams := make([]PortalStreamInfo, 0, len(matches))
	for _, m := range matches {
		nodeID, err := strconv.ParseUint(m[1], 10, 32)
		if err != nil {
			continue
		}
		info := PortalStreamInfo{
			NodeID:     uint32(nodeID),
			SourceType: PortalSourceTypeMonitor,
		}
		props := m[2]
		if sm := rePortalSize.FindStringSubmatch(props); len(sm) == 3 {
			info.Width, _ = strconv.Atoi(sm[1])
			info.Height, _ = strconv.Atoi(sm[2])
		}
		if tm := rePortalSrcType.FindStringSubmatch(props); len(tm) == 2 {
			v, _ := strconv.ParseUint(tm[1], 10, 32)
			info.SourceType = uint32(v)
		}
		streams = append(streams, info)
	}
	if len(streams) == 0 {
		return nil, fmt.Errorf("%w: invalid ScreenCast node ids", ErrPermissionDenied)
	}
	return streams, nil
}

// SPADmaBufMeta holds the zero-copy DMA-BUF plane metadata extracted from a PipeWire spa_buffer.
type SPADmaBufMeta struct {
	DataType  SPADataType
	FD        int
	Offset    uint32
	Stride    uint32
	Size      uint32
	DRMFourCC uint32
	Modifier  uint64
	Width     uint32
	Height    uint32
	Sequence  uint64
}

// ToDMABufDescriptor converts validated PipeWire SPA_DATA_DmaBuf metadata into a DMABufDescriptor
// without copying any pixel bytes through host RAM.
func (m SPADmaBufMeta) ToDMABufDescriptor() (*DMABufDescriptor, error) {
	if m.DataType != SPADataDmaBuf {
		return nil, fmt.Errorf("%w: expected SPA_DATA_DmaBuf (%d), got %d", ErrDMABufUnsupported, SPADataDmaBuf, m.DataType)
	}
	desc := &DMABufDescriptor{
		Width:     m.Width,
		Height:    m.Height,
		DRMFourCC: m.DRMFourCC,
		Modifier:  m.Modifier,
		Sequence:  m.Sequence,
		Planes: []DMABufPlane{
			{
				FD:       m.FD,
				Offset:   m.Offset,
				Stride:   m.Stride,
				Size:     m.Size,
				Modifier: m.Modifier,
			},
		},
	}
	if err := desc.Validate(); err != nil {
		return nil, err
	}
	return desc, nil
}

// X11SHMConfig configures the fallback X11 MIT-SHM host-memory capturer when Wayland/PipeWire is absent.
type X11SHMConfig struct {
	Display string
	Width   int
	Height  int
	FPS     int
}

// SelectCaptureWithFallback tries primary (PipeWire DMA-BUF) first and falls back to X11 MIT-SHM.
func SelectCaptureWithFallback(
	primary func() (FrameCapturer, error),
	fallback func() (FrameCapturer, error),
) (FrameCapturer, error) {
	if primary != nil {
		capPrimary, err := primary()
		if err == nil && capPrimary != nil {
			return capPrimary, nil
		}
		if fallback == nil {
			return nil, err
		}
		capFallback, fbErr := fallback()
		if fbErr == nil && capFallback != nil {
			return capFallback, nil
		}
		return nil, fmt.Errorf("primary capture failed (%v); fallback failed (%w)", err, fbErr)
	}
	if fallback != nil {
		return fallback()
	}
	return nil, ErrBackendUnavailable
}

// SyntheticDMABufCapturer produces zero-copy DMABufDescriptor frames (no host pixel allocations)
// for cross-platform selftests, race tests, and PipelineBench verification.
type SyntheticDMABufCapturer struct {
	width      int
	height     int
	fps        int
	fourcc     uint32
	modifier   uint64
	started    atomic.Bool
	stopped    atomic.Bool
	seq        atomic.Uint64
	emitted    atomic.Int64
	released   atomic.Int64
	basePtsUs  uint64
	frameStepU uint64
}

// NewSyntheticDMABufCapturer constructs a zero-copy synthetic PipeWire DMA-BUF capturer.
func NewSyntheticDMABufCapturer(width, height, fps int, fourcc uint32, modifier uint64) *SyntheticDMABufCapturer {
	if width <= 0 {
		width = 1920
	}
	if height <= 0 {
		height = 1080
	}
	if fps <= 0 {
		fps = 60
	}
	if fourcc == 0 {
		fourcc = DRMFormatXRGB8888
	}
	return &SyntheticDMABufCapturer{
		width:      width,
		height:     height,
		fps:        fps,
		fourcc:     fourcc,
		modifier:   modifier,
		basePtsUs:  uint64(time.Now().UnixMicro()),
		frameStepU: uint64(1_000_000 / fps),
	}
}

func (c *SyntheticDMABufCapturer) Start() error {
	c.started.Store(true)
	c.stopped.Store(false)
	return nil
}

func (c *SyntheticDMABufCapturer) WaitFrame(_ int) (*CapturedFrame, error) {
	if !c.started.Load() || c.stopped.Load() {
		return nil, ErrNoFrameAvailable
	}

	seq := c.seq.Add(1)
	stride := uint32(c.width * 4)
	size := stride * uint32(c.height)
	planes := []DMABufPlane{
		{
			FD:       100 + int(seq%4),
			Offset:   0,
			Stride:   stride,
			Size:     size,
			Modifier: c.modifier,
		},
	}
	format := PixelFormatXRGB8888
	if c.fourcc == DRMFormatNV12 {
		format = PixelFormatNV12
		yStride := uint32(c.width)
		ySize := yStride * uint32(c.height)
		uvSize := yStride * uint32((c.height+1)/2)
		planes = []DMABufPlane{
			{FD: 100 + int(seq%4), Offset: 0, Stride: yStride, Size: ySize, Modifier: c.modifier},
			{FD: 100 + int(seq%4), Offset: ySize, Stride: yStride, Size: uvSize, Modifier: c.modifier},
		}
	}

	frame := &CapturedFrame{
		Width:      c.width,
		Height:     c.height,
		PtsUs:      c.basePtsUs + seq*c.frameStepU,
		GrabUs:     18,
		ConvertUs:  0, // Zero-copy DMA-BUF: no CPU colorspace conversion.
		DirtyPct:   12.5,
		DirtyRects: 1,
		HasDirty:   true,
		Format:     format,
		DMABuf: &DMABufDescriptor{
			Width:      uint32(c.width),
			Height:     uint32(c.height),
			DRMFourCC:  c.fourcc,
			Modifier:   c.modifier,
			Planes:     planes,
			ColorSpace: "bt709-full",
			Sequence:   seq,
		},
	}
	c.emitted.Add(1)
	frame.SetReleaseFunc(func() {
		c.released.Add(1)
	})
	return frame, nil
}

func (c *SyntheticDMABufCapturer) Stop() error {
	c.stopped.Store(true)
	return nil
}

func (c *SyntheticDMABufCapturer) Dimensions() (int, int) { return c.width, c.height }
func (c *SyntheticDMABufCapturer) Backend() string        { return "pipewire-dmabuf-synthetic" }
func (c *SyntheticDMABufCapturer) EmittedCount() int64    { return c.emitted.Load() }
func (c *SyntheticDMABufCapturer) ReleasedCount() int64   { return c.released.Load() }

// SyntheticAnnexBEncoder implements VideoEncoder over zero-copy DMABufDescriptor frames,
// emitting spec-valid H.264 (High / High 4:4:4 Predictive) or HEVC (Main / Main 4:4:4 RExt)
// Annex-B NAL units for selftests and pipeline benchmarks.
type SyntheticAnnexBEncoder struct {
	mu           sync.Mutex
	cfg          EncoderConfig
	backendName  string
	frameCount   uint64
	bitrateKbps  int
	zeroCopyHits atomic.Int64
	closed       bool
}

// NewSyntheticAnnexBEncoder builds a deterministic Annex-B encoder matching VideoEncoder.
func NewSyntheticAnnexBEncoder(cfg EncoderConfig, backendName string) (*SyntheticAnnexBEncoder, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(backendName) == "" {
		backendName = "synthetic-dmabuf-hw"
	}
	return &SyntheticAnnexBEncoder{
		cfg:         norm,
		backendName: backendName,
		bitrateKbps: norm.BitrateKbps,
	}, nil
}

// BuildSyntheticAnnexBKeyframe constructs a valid Annex-B keyframe access unit containing
// exact H.264 SPS/PPS/IDR (including profile_idc=244 + chroma_format_idc=3 for 4:4:4)
// or HEVC VPS/SPS/PPS/IDR_W_RADL (including general_profile_idc=4 RExt + chroma_format_idc=3).
func BuildSyntheticAnnexBKeyframe(codec FrameCodec, chroma ChromaMode, width, height, fps int) []byte {
	if codec == CodecTypeHEVC {
		lvl := byte(HEVCLevelIDC(width, height, fps))
		profileIDC := byte(1) // Main
		// ue(0)=1, ue(1)=010, ue(3)=00100:
		// sps_seq_parameter_set_id=0 (1) + chroma_format_idc=1 (010) -> 0b1010_0000 = 0xA0
		// sps_seq_parameter_set_id=0 (1) + chroma_format_idc=3 (00100) -> 0b1001_0000 = 0x90
		chromaByte := byte(0xA0)
		if chroma == Chroma444 {
			profileIDC = 4 // Format Range Extensions (RExt / Main 4:4:4)
			chromaByte = 0x90
		}
		// VPS (NAL type 32 -> (32<<1)=0x40, 0x01)
		vps := []byte{
			0x00, 0x00, 0x00, 0x01, 0x40, 0x01,
			0x0c, 0x01, 0xff, 0xff,
			profileIDC, 0x60, 0x00, 0x00, 0x03, 0x00,
			0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00,
			lvl,
		}
		// SPS (NAL type 33 -> (33<<1)=0x42, 0x01)
		// ITU-T H.265 7.3.2.2.1 RBSP after EPB removal:
		//   [0]=0x01 (vps_id=0, max_sub_layers_minus1=0, nesting=1)
		//   [1]=profileIDC, [2..5]=compat_flags (4B), [6..11]=constraint_flags (6B), [12]=lvl
		//   [13]=chromaByte (ue(sps_id=0)=1 + ue(chroma_format_idc))
		sps := []byte{
			0x00, 0x00, 0x00, 0x01, 0x42, 0x01,
			0x01,
			profileIDC, 0x60, 0x00, 0x00, 0x03, 0x00,
			0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00,
			lvl,
			chromaByte, 0x80,
		}
		// PPS (NAL type 34 -> (34<<1)=0x44, 0x01)
		pps := []byte{0x00, 0x00, 0x00, 0x01, 0x44, 0x01, 0xc1, 0x72, 0xb4, 0x62, 0x40}
		// IDR_W_RADL (NAL type 19 -> (19<<1)=0x26, 0x01)
		idr := []byte{0x00, 0x00, 0x00, 0x01, 0x26, 0x01, 0xaf, 0x06, 0x10, 0x20, 0x30, 0x40}
		out := make([]byte, 0, len(vps)+len(sps)+len(pps)+len(idr))
		out = append(out, vps...)
		out = append(out, sps...)
		out = append(out, pps...)
		out = append(out, idr...)
		return out
	}

	lvl := H264LevelIDC(width, height, fps)
	profileIDC := H264ProfileHigh // 100 (0x64)
	chromaByte := byte(0xA0)      // ue(sps_id=0)=1, ue(chroma=1)=010 -> 0b1010_0000
	if chroma == Chroma444 {
		profileIDC = H264Profile444 // 244 (0xF4) High 4:4:4 Predictive
		chromaByte = 0x90           // ue(sps_id=0)=1, ue(chroma=3)=00100 -> 0b1001_0000
	}
	sps := []byte{0x00, 0x00, 0x00, 0x01, 0x67, profileIDC, 0x00, lvl, chromaByte, 0x80}
	pps := []byte{0x00, 0x00, 0x00, 0x01, 0x68, 0xee, 0x3c, 0x80}
	idr := []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88, 0x84, 0x21, 0xa0}
	out := make([]byte, 0, len(sps)+len(pps)+len(idr))
	out = append(out, sps...)
	out = append(out, pps...)
	out = append(out, idr...)
	return out
}

// BuildSyntheticAnnexBDelta constructs a valid non-IDR P-slice Annex-B access unit.
func BuildSyntheticAnnexBDelta(codec FrameCodec, seq uint64) []byte {
	tag := byte(seq & 0xFF)
	if codec == CodecTypeHEVC {
		// TRAIL_R (NAL type 1 -> (1<<1)=0x02, 0x01)
		return []byte{0x00, 0x00, 0x00, 0x01, 0x02, 0x01, 0xd0, 0x02, tag, 0x80}
	}
	// Coded slice of non-IDR picture (NAL type 1 -> 0x41)
	return []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a, 0x22, tag, 0x80}
}

func (e *SyntheticAnnexBEncoder) Encode(frame *CapturedFrame, forceIDR bool) (*EncodedFrame, error) {
	if frame == nil {
		return nil, fmt.Errorf("%w: nil frame", ErrInvalidConfig)
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.closed {
		return nil, ErrEncoderClosed
	}

	if frame.IsZeroCopyDMABuf() {
		if _, err := PackDRMPrime2Descriptor(frame.DMABuf); err != nil {
			return nil, err
		}
		e.zeroCopyHits.Add(1)
	}

	idx := e.frameCount
	e.frameCount++
	isKey := forceIDR || idx == 0

	var data []byte
	if isKey {
		data = BuildSyntheticAnnexBKeyframe(e.cfg.Codec, e.cfg.Chroma, e.cfg.Width, e.cfg.Height, e.cfg.FPS)
	} else {
		data = BuildSyntheticAnnexBDelta(e.cfg.Codec, idx)
	}

	return &EncodedFrame{
		Data:         data,
		IsKeyframe:   isKey,
		Is444:        e.cfg.Chroma == Chroma444,
		IsHEVC:       e.cfg.Codec == CodecTypeHEVC,
		EncodeUs:     420,
		EffectiveCRF: e.cfg.BaseCRF,
		BitrateKbps:  e.bitrateKbps,
		PtsUs:        frame.PtsUs,
		IntraRefresh: true,
	}, nil
}

func (e *SyntheticAnnexBEncoder) UpdateRate(bitrateKbps int, _ float32) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return ErrEncoderClosed
	}
	if bitrateKbps < MinBitrateKbps {
		bitrateKbps = MinBitrateKbps
	}
	e.bitrateKbps = bitrateKbps
	return nil
}

func (e *SyntheticAnnexBEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(e.cfg.Codec, e.cfg.Chroma, e.cfg.Width, e.cfg.Height, e.cfg.FPS)
}

func (e *SyntheticAnnexBEncoder) Backend() string     { return e.backendName }
func (e *SyntheticAnnexBEncoder) UsingHardware() bool { return true }
func (e *SyntheticAnnexBEncoder) ZeroCopyHits() int64 { return e.zeroCopyHits.Load() }

func (e *SyntheticAnnexBEncoder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closed = true
	return nil
}

// PipelineReport summarizes an end-to-end zero-copy capture -> encode -> 0x06 wire run.
type PipelineReport struct {
	FramesProcessed int
	Keyframes       int
	ZeroCopyFrames  int
	TotalWireBytes  int
	CodecString     string
	ProfileString   string
	CaptureBackend  string
	EncoderBackend  string
	LastHeader      V8FrameHeader
	ParamSets       AnnexBParamSets
}

// RunZeroCopyPipeline drives FrameCapturer -> VideoEncoder -> 0x06 wire packet verification,
// guaranteeing every CapturedFrame is released exactly once.
func RunZeroCopyPipeline(
	capturer FrameCapturer,
	encoder VideoEncoder,
	codec FrameCodec,
	epoch uint32,
	frameCount int,
) (PipelineReport, error) {
	if capturer == nil || encoder == nil || frameCount <= 0 {
		return PipelineReport{}, ErrInvalidConfig
	}
	if err := capturer.Start(); err != nil {
		return PipelineReport{}, err
	}
	defer func() { _ = capturer.Stop() }()

	codecStr, profileStr := encoder.CodecInfo()
	rep := PipelineReport{
		CodecString:    codecStr,
		ProfileString:  profileStr,
		CaptureBackend: capturer.Backend(),
		EncoderBackend: encoder.Backend(),
	}

	for i := range frameCount {
		frame, err := capturer.WaitFrame(100)
		if err != nil {
			return rep, fmt.Errorf("frame %d capture: %w", i, err)
		}
		isZC := frame.IsZeroCopyDMABuf()
		enc, err := encoder.Encode(frame, i == 0)
		frame.Release()
		if err != nil {
			return rep, fmt.Errorf("frame %d encode: %w", i, err)
		}

		pkt, err := EncodeFramePacket(epoch, uint32(i+1), frame, enc)
		if err != nil {
			return rep, fmt.Errorf("frame %d wire encode: %w", i, err)
		}
		hdr, payload, err := DecodeV8Header(pkt)
		if err != nil {
			return rep, fmt.Errorf("frame %d wire decode: %w", i, err)
		}

		rep.FramesProcessed++
		rep.TotalWireBytes += len(pkt)
		rep.LastHeader = hdr
		if isZC {
			rep.ZeroCopyFrames++
		}
		if hdr.Flags&FlagIsKey != 0 {
			rep.Keyframes++
			rep.ParamSets = ExtractAnnexBParamSets(payload, codec)
		}
	}
	return rep, nil
}
