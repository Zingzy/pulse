package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

const (
	WireMagicV8     byte = 0x06
	WireHeaderLenV8      = 32

	FlagV8IsKey       byte = 0x01
	FlagV8IsPaintover byte = 0x02
	FlagV8Is444       byte = 0x04

	// Compact binary client-to-host input opcodes (alongside JSON InputEvent envelopes).
	InputMagicMouseMove   byte = 0x02
	InputMagicMouseButton byte = 0x03
	InputMagicScroll      byte = 0x04
	InputMagicKey         byte = 0x05

	// WireMagicCursor is the 0x09 binary wire magic for hardware cursor plane updates:
	//   [0]     magic = 0x09
	//   [1..3]  hotX  (u16 LE)
	//   [3..5]  hotY  (u16 LE)
	//   [5..7]  w     (u16 LE)
	//   [7..9]  h     (u16 LE)
	//   [9..13] hash  (u32 LE, FNV-1a 32-bit hash of RGBA pixels)
	//   [13..]  rgba  (w * h * 4 bytes, straight RGBA8888)
	WireMagicCursor     byte = 0x09
	CursorWireHeaderLen      = 13
	CursorMaxDim             = 256

	cursorFNVOffset32 uint32 = 2166136261
	cursorFNVPrime32  uint32 = 16777619

	InputScrollFlagHasPos byte = 0x01
	InputScrollFlagLines  byte = 0x02

	CodecH264HighHW      = "avc1.640028"
	ProfileH264HighHW    = "high-hw"
	CodecH264High444HW   = "avc1.F40033"
	ProfileH264High444HW = "high444-hw"

	CodecHEVCHW      = "hvc1.1.6.L120.90"
	ProfileHEVCHW    = "hevc-hw"
	CodecHEVC444HW   = "hvc1.4.10.L120.90"
	ProfileHEVC444HW = "hevc444-hw"

	// Demo top-left glass-to-glass latency barcode geometry (pure luma, 8px-aligned cells).
	BarcodeMagic      byte = 0xA5
	BarcodeOriginX         = 8
	BarcodeOriginY         = 8
	BarcodeCellW           = 8
	BarcodeCellH           = 12
	BarcodeCols            = 40
	BarcodeRows            = 2
	BarcodePayloadLen      = 10

	DefaultBaseCRF       float32 = 18.0
	DefaultBitrateKbps   int     = 8000
	DefaultMaxKbps       int     = 12000
	MinBitrateKbps       int     = 800
	MotionCRFBoost       float32 = 5.0
	DirtyLowThresholdPct float32 = 35.0
	DirtyHighThreshold   float32 = 50.0
	PaintoverCRF         float32 = 10.0
	PaintoverMinLastCRF  float32 = 12.0
)

// V8FrameHeader represents the exact 32-byte little-endian wire protocol 0x06 header
// shared with Linux v8-daemon and pulse-video-worker.js.
//
// Layout:
//   [0]      magic        = 0x06
//   [1]      flags        (0x01=isKey, 0x02=isPaintover, 0x04=is444)
//   [2..4]   width        (u16 LE)
//   [4..6]   height       (u16 LE)
//   [6..10]  epoch        (u32 LE)
//   [10..14] fid          (u32 LE)
//   [14..22] serverPtsUs  (u64 LE)
//   [22..26] grabConvUs   (u32 LE)
//   [26..30] encUs        (u32 LE)
//   [30..32] crfQ4        (u16 LE, uint16(round(crf * 16)))
//   [32..]   Annex-B H.264/HEVC access unit bytes
type V8FrameHeader struct {
	Magic       byte
	Flags       byte
	Width       uint16
	Height      uint16
	Epoch       uint32
	FrameID     uint32
	ServerPtsUs uint64
	GrabConvUs  uint32
	EncUs       uint32
	CRFQ4       uint16
}

func EncodeCRFQ4(crf float32) uint16 {
	if crf <= 0 || math.IsNaN(float64(crf)) || math.IsInf(float64(crf), 0) {
		return 0
	}
	v := math.Round(float64(crf) * 16.0)
	if v < 0 {
		return 0
	}
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

func DecodeCRFQ4(q4 uint16) float32 {
	return float32(q4) / 16.0
}

func EncodeV8Header(dst []byte, hdr V8FrameHeader) error {
	if len(dst) < WireHeaderLenV8 {
		return errors.New("v8: header buffer too small")
	}
	dst[0] = WireMagicV8
	dst[1] = hdr.Flags
	binary.LittleEndian.PutUint16(dst[2:4], hdr.Width)
	binary.LittleEndian.PutUint16(dst[4:6], hdr.Height)
	binary.LittleEndian.PutUint32(dst[6:10], hdr.Epoch)
	binary.LittleEndian.PutUint32(dst[10:14], hdr.FrameID)
	binary.LittleEndian.PutUint64(dst[14:22], hdr.ServerPtsUs)
	binary.LittleEndian.PutUint32(dst[22:26], hdr.GrabConvUs)
	binary.LittleEndian.PutUint32(dst[26:30], hdr.EncUs)
	binary.LittleEndian.PutUint16(dst[30:32], hdr.CRFQ4)
	return nil
}

func EncodeV8Frame(hdr V8FrameHeader, annexB []byte) []byte {
	hdr.Magic = WireMagicV8
	pkt := make([]byte, WireHeaderLenV8+len(annexB))
	_ = EncodeV8Header(pkt[:WireHeaderLenV8], hdr)
	if len(annexB) > 0 {
		copy(pkt[WireHeaderLenV8:], annexB)
	}
	return pkt
}

func DecodeV8Header(pkt []byte) (V8FrameHeader, []byte, error) {
	if len(pkt) < WireHeaderLenV8 {
		return V8FrameHeader{}, nil, errors.New("v8: truncated 0x06 packet")
	}
	if pkt[0] != WireMagicV8 {
		return V8FrameHeader{}, nil, errors.New("v8: unexpected magic byte")
	}
	hdr := V8FrameHeader{
		Magic:       pkt[0],
		Flags:       pkt[1],
		Width:       binary.LittleEndian.Uint16(pkt[2:4]),
		Height:      binary.LittleEndian.Uint16(pkt[4:6]),
		Epoch:       binary.LittleEndian.Uint32(pkt[6:10]),
		FrameID:     binary.LittleEndian.Uint32(pkt[10:14]),
		ServerPtsUs: binary.LittleEndian.Uint64(pkt[14:22]),
		GrabConvUs:  binary.LittleEndian.Uint32(pkt[22:26]),
		EncUs:       binary.LittleEndian.Uint32(pkt[26:30]),
		CRFQ4:       binary.LittleEndian.Uint16(pkt[30:32]),
	}
	return hdr, pkt[WireHeaderLenV8:], nil
}

// ComputeBarcodeChecksum computes the 8-bit rotating XOR checksum over the first 9 barcode bytes.
func ComputeBarcodeChecksum(data [9]byte) byte {
	var c byte = 0x5A
	for _, b := range data {
		c ^= b
		c = (c << 1) | (c >> 7)
	}
	return c
}

// EncodeBarcodePayload encodes a frame index (24-bit) and Unix microsecond wall clock
// (32-bit Unix ms + 8-bit 4us sub-ms fraction) into the 10-byte barcode payload.
func EncodeBarcodePayload(frameIdx uint64, wallUnixUs uint64) [BarcodePayloadLen]byte {
	var out [BarcodePayloadLen]byte
	out[0] = BarcodeMagic
	f24 := uint32(frameIdx & 0xFFFFFF)
	out[1] = byte(f24 >> 16)
	out[2] = byte(f24 >> 8)
	out[3] = byte(f24)
	wallMs := uint32(wallUnixUs / 1000)
	binary.BigEndian.PutUint32(out[4:8], wallMs)
	subMs4Us := byte((wallUnixUs % 1000) / 4)
	out[8] = subMs4Us
	var prefix [9]byte
	copy(prefix[:], out[:9])
	out[9] = ComputeBarcodeChecksum(prefix)
	return out
}

// DecodeBarcodePayload validates magic and checksum and extracts frame index and sub-ms wall clock.
func DecodeBarcodePayload(raw [BarcodePayloadLen]byte) (frameIdx uint32, wallMs uint32, subMs4Us uint8, ok bool) {
	if raw[0] != BarcodeMagic {
		return 0, 0, 0, false
	}
	var prefix [9]byte
	copy(prefix[:], raw[:9])
	if raw[9] != ComputeBarcodeChecksum(prefix) {
		return 0, 0, 0, false
	}
	frameIdx = (uint32(raw[1]) << 16) | (uint32(raw[2]) << 8) | uint32(raw[3])
	wallMs = binary.BigEndian.Uint32(raw[4:8])
	subMs4Us = raw[8]
	return frameIdx, wallMs, subMs4Us, true
}

// ComputeAdaptiveCRF computes the content-adaptive effective CRF from baseCRF, dirtyPct,
// and voxl FlowController congestion delta.
func ComputeAdaptiveCRF(baseCRF, dirtyPct, flowDelta float32) (crf float32, useROI bool) {
	if baseCRF <= 0 {
		baseCRF = DefaultBaseCRF
	}
	if flowDelta < 0 {
		flowDelta = 0
	}
	if dirtyPct < DirtyLowThresholdPct {
		crf = baseCRF + flowDelta
		useROI = true
	} else if dirtyPct >= DirtyHighThreshold {
		crf = baseCRF + MotionCRFBoost + flowDelta
		useROI = false
	} else {
		t := (dirtyPct - DirtyLowThresholdPct) / (DirtyHighThreshold - DirtyLowThresholdPct)
		crf = baseCRF + MotionCRFBoost*t + flowDelta
		useROI = false
	}
	if crf < 1.0 {
		crf = 1.0
	} else if crf > 51.0 {
		crf = 51.0
	}
	return crf, useROI
}

// ComputeTargetBitrateKbps maps a base bitrate and voxl congestion CRF delta (0..+8)
// onto a smooth VideoToolbox bitrate target and quality scalar (0.0..1.0).
func ComputeTargetBitrateKbps(baseKbps int, flowDelta float32) (bitrateKbps int, quality float32) {
	if baseKbps <= 0 {
		baseKbps = DefaultBitrateKbps
	}
	if flowDelta < 0 {
		flowDelta = 0
	}
	if flowDelta > flowCRFDeltaMax {
		flowDelta = flowCRFDeltaMax
	}
	// Each +1 CRF step scales bitrate by ~0.87x (so +8 delta reduces bitrate to ~33%).
	scale := math.Pow(0.87, float64(flowDelta))
	target := int(math.Round(float64(baseKbps) * scale))
	if target < MinBitrateKbps {
		target = MinBitrateKbps
	}
	if target > baseKbps {
		target = baseKbps
	}
	// Quality maps smoothly from 0.78 (clean) down to 0.46 (max congestion).
	quality = float32(0.78 - 0.04*float64(flowDelta))
	if quality < 0.35 {
		quality = 0.35
	}
	return target, quality
}

// H264LevelIDC returns the minimum ITU-T H.264 Table A-1 level_idc (floor 4.0 = 0x28)
// covering the stream's macroblock frame size (MaxFS) and macroblock rate (MaxMBPS).
func H264LevelIDC(width, height, fps int) byte {
	if width <= 0 {
		width = 1920
	}
	if height <= 0 {
		height = 1080
	}
	if fps <= 0 {
		fps = 60
	}
	mbW := int64((width + 15) / 16)
	mbH := int64((height + 15) / 16)
	fs := mbW * mbH
	mbps := fs * int64(fps)

	type avcLevel struct {
		idc     byte
		maxFS   int64
		maxMBPS int64
	}
	levels := [...]avcLevel{
		{0x28, 8192, 245760},    // 4.0 (e.g. 720p60, 1080p30)
		{0x2A, 8704, 522240},    // 4.2 (e.g. 1080p60, 720p120)
		{0x32, 22080, 589824},   // 5.0
		{0x33, 36864, 983040},   // 5.1 (e.g. 1080p120, 4K30)
		{0x34, 36864, 2073600},  // 5.2 (e.g. Retina 3024x1964@60, 4K60)
		{0x3C, 139264, 4177920}, // 6.0 (e.g. Retina 3024x1964@120, 4K120)
		{0x3D, 139264, 8355840}, // 6.1 (e.g. 8K30)
		{0x3E, 139264, 16711680},
	}
	for _, lv := range levels {
		if fs <= lv.maxFS && mbps <= lv.maxMBPS {
			return lv.idc
		}
	}
	return 0x3E // 6.2
}

// HEVCLevelIDC returns the minimum ITU-T H.265 Table A.8 general_level_idc (level * 30, floor L120 = 4.0)
// covering the stream's luma picture size (MaxLumaPs) and luma sample rate (MaxLumaSr).
func HEVCLevelIDC(width, height, fps int) int {
	if width <= 0 {
		width = 1920
	}
	if height <= 0 {
		height = 1080
	}
	if fps <= 0 {
		fps = 60
	}
	lumaPs := int64(width) * int64(height)
	lumaSr := lumaPs * int64(fps)

	type hevcLevel struct {
		idc       int
		maxLumaPs int64
		maxLumaSr int64
	}
	levels := [...]hevcLevel{
		{120, 2228224, 66846720},     // 4.0 (e.g. 720p60, 1080p30)
		{123, 2228224, 133693440},    // 4.1 (e.g. 1080p60, 720p120)
		{150, 8912896, 267386880},    // 5.0 (e.g. 1080p120, Retina@30)
		{153, 8912896, 534773760},    // 5.1 (e.g. Retina 3024x1964@60, 4K60)
		{156, 8912896, 1069547520},   // 5.2 (e.g. Retina 3024x1964@120, 4K120)
		{180, 35651584, 1069547520},  // 6.0 (e.g. 8K30)
		{183, 35651584, 2139095040},  // 6.1 (e.g. 8K60)
		{186, 35651584, 4278190080},  // 6.2 (e.g. 8K120)
	}
	for _, lv := range levels {
		if lumaPs <= lv.maxLumaPs && lumaSr <= lv.maxLumaSr {
			return lv.idc
		}
	}
	return 186 // 6.2
}

// CodecInfoForStream returns the spec-accurate WebCodecs codec string and profile label
// for the given codec, chroma mode, resolution, and frame rate.
func CodecInfoForStream(codec FrameCodec, chroma ChromaMode, width, height, fps int) (string, string) {
	if codec == CodecTypeHEVC {
		lvl := HEVCLevelIDC(width, height, fps)
		if chroma == Chroma444 {
			return fmt.Sprintf("hvc1.4.10.L%d.90", lvl), ProfileHEVC444HW
		}
		return fmt.Sprintf("hvc1.1.6.L%d.90", lvl), ProfileHEVCHW
	}
	lvl := H264LevelIDC(width, height, fps)
	if chroma == Chroma444 {
		return fmt.Sprintf("avc1.F400%02X", lvl), ProfileH264High444HW
	}
	return fmt.Sprintf("avc1.6400%02X", lvl), ProfileH264HighHW
}

// CodecInfoFor returns the default WebCodecs codec string and profile label for a codec+chroma pair.
func CodecInfoFor(codec FrameCodec, chroma ChromaMode) (string, string) {
	if codec == CodecTypeHEVC {
		if chroma == Chroma444 {
			return CodecHEVC444HW, ProfileHEVC444HW
		}
		return CodecHEVCHW, ProfileHEVCHW
	}
	if chroma == Chroma444 {
		return CodecH264High444HW, ProfileH264High444HW
	}
	return CodecH264HighHW, ProfileH264HighHW
}

// HelloMessage is sent as JSON immediately upon /ws connect.
type HelloMessage struct {
	Type       string `json:"t"`
	Codec      string `json:"codec"`
	Profile    string `json:"profile"`
	Chroma     string `json:"chroma"`
	W          int    `json:"w"`
	H          int    `json:"h"`
	FPS        int    `json:"fps"`
	AllowInput bool   `json:"allow_input"`
	Audio      bool   `json:"audio"`
}

// ClipboardMessage is pushed as JSON on /ws and /wt when host clipboard content changes.
type ClipboardMessage struct {
	Type string `json:"t"`
	Text string `json:"text"`
}

// InputEvent is the client-to-server JSON control/input envelope on /ws and /wt.
type InputEvent struct {
	Type         string  `json:"t"`
	Epoch        uint32  `json:"ep,omitempty"`
	EpochAlt     uint32  `json:"epoch,omitempty"`
	Fid          uint32  `json:"fid,omitempty"`
	Force        bool    `json:"force,omitempty"`
	X            float64 `json:"x,omitempty"`
	Y            float64 `json:"y,omitempty"`
	Button       byte    `json:"b,omitempty"`
	Down         bool    `json:"d,omitempty"`
	DX           float64 `json:"dx,omitempty"`
	DY           float64 `json:"dy,omitempty"`
	Keysym       uint32  `json:"ks,omitempty"`
	Text         string  `json:"text,omitempty"`
	Clip         string  `json:"clip,omitempty"`
	ScrollSeq    uint32  `json:"scrollSeq,omitempty"`
	ScrollSeqAlt uint32  `json:"scroll_seq,omitempty"`
	Seq          uint32  `json:"seq,omitempty"`
	TS           float64 `json:"ts,omitempty"`
	W            int     `json:"w,omitempty"`
	H            int     `json:"h,omitempty"`
	Width        int     `json:"width,omitempty"`
	Height       int     `json:"height,omitempty"`
	H264444      *bool   `json:"h264_444,omitempty"`
	HEVC444      *bool   `json:"hevc_444,omitempty"`
	H264         *bool   `json:"h264,omitempty"`
	HEVC         *bool   `json:"hevc,omitempty"`
}

// ResizeDimensions returns the requested width and height from either w/h or width/height.
func (ev InputEvent) ResizeDimensions() (int, int) {
	w := ev.W
	if w <= 0 {
		w = ev.Width
	}
	h := ev.H
	if h <= 0 {
		h = ev.Height
	}
	return w, h
}

// ClipboardText returns the clipboard payload from either text or clip.
func (ev InputEvent) ClipboardText() string {
	if ev.Text != "" {
		return ev.Text
	}
	return ev.Clip
}

// EffectiveScrollSeq returns the client scroll sequence number from any accepted alias.
func (ev InputEvent) EffectiveScrollSeq() uint32 {
	if ev.ScrollSeq > 0 {
		return ev.ScrollSeq
	}
	if ev.ScrollSeqAlt > 0 {
		return ev.ScrollSeqAlt
	}
	return ev.Seq
}

// ScrollAckMessage reconciles client-side 120 Hz Scroll Timewarp with exact host deltas.
type ScrollAckMessage struct {
	Type      string  `json:"t"`
	ScrollSeq uint32  `json:"scrollSeq"`
	Seq       uint32  `json:"seq"`
	ActualDX  float64 `json:"actualDx"`
	ActualDY  float64 `json:"actualDy"`
	DX        float64 `json:"dx"`
	DY        float64 `json:"dy"`
	Rect      []int   `json:"rect,omitempty"`
	Moved     *bool   `json:"moved,omitempty"`
}

func sanitizeFiniteFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// BuildScrollAckWithBoundsJSON encodes a canonical scrollAck envelope carrying viewport
// rect [0, 0, w, h] and moved=true when non-zero scroll occurred.
func BuildScrollAckWithBoundsJSON(seq uint32, actualDX, actualDY float64, w, h int) string {
	dx := sanitizeFiniteFloat(actualDX)
	dy := sanitizeFiniteFloat(actualDY)
	moved := math.Abs(dx) > 0 || math.Abs(dy) > 0
	msg := ScrollAckMessage{
		Type:      "scrollAck",
		ScrollSeq: seq,
		Seq:       seq,
		ActualDX:  dx,
		ActualDY:  dy,
		DX:        dx,
		DY:        dy,
		Moved:     &moved,
	}
	if moved && w > 0 && h > 0 {
		msg.Rect = []int{0, 0, w, h}
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return fmt.Sprintf(`{"t":"scrollAck","scrollSeq":%d,"seq":%d,"actualDx":0,"actualDy":0,"moved":false}`, seq, seq)
	}
	return string(raw)
}

// BuildScrollAckJSON encodes a Track A-compatible scrollAck envelope.
func BuildScrollAckJSON(seq uint32, actualDX, actualDY float64) string {
	return BuildScrollAckWithBoundsJSON(seq, actualDX, actualDY, 0, 0)
}

// PongMessage is the canonical server response to client { t: "ping", ts }.
type PongMessage struct {
	Type      string  `json:"t"`
	TS        float64 `json:"ts"`
	ScrollAck bool    `json:"scrollAck"`
}

// BuildPongJSON encodes a ping response for client RTT estimation with scrollAck capability.
func BuildPongJSON(ts float64) string {
	raw, err := json.Marshal(PongMessage{
		Type:      "pong",
		TS:        sanitizeFiniteFloat(ts),
		ScrollAck: true,
	})
	if err != nil {
		return `{"t":"pong","ts":0,"scrollAck":true}`
	}
	return string(raw)
}

// CursorFrame represents a 0x09 PULSE_CURSOR hardware cursor plane update.
type CursorFrame struct {
	HotX uint16
	HotY uint16
	W    uint16
	H    uint16
	Hash uint32
	RGBA []byte
}

// HashCursorRGBA computes the fast FNV-1a 32-bit hash over straight RGBA8888 cursor pixels.
func HashCursorRGBA(rgba []byte) uint32 {
	h := cursorFNVOffset32
	for _, b := range rgba {
		h ^= uint32(b)
		h *= cursorFNVPrime32
	}
	return h
}

func validateCursorGeometry(hotX, hotY, w, h uint16, rgbaLen int) error {
	if w == 0 || h == 0 || w > CursorMaxDim || h > CursorMaxDim {
		return errors.New("v8-cursor: invalid cursor dimensions")
	}
	if hotX >= w || hotY >= h {
		return errors.New("v8-cursor: hotspot out of bounds")
	}
	if rgbaLen != 0 && rgbaLen != int(w)*int(h)*4 {
		return errors.New("v8-cursor: RGBA payload size mismatch")
	}
	return nil
}

// EncodeCursorFrame packs a 0x09 PULSE_CURSOR packet matching Linux v8 and viewer.js bit-for-bit.
func EncodeCursorFrame(f CursorFrame) ([]byte, error) {
	if err := validateCursorGeometry(f.HotX, f.HotY, f.W, f.H, len(f.RGBA)); err != nil {
		return nil, err
	}
	hash := f.Hash
	if hash == 0 && len(f.RGBA) > 0 {
		hash = HashCursorRGBA(f.RGBA)
	}
	pkt := make([]byte, CursorWireHeaderLen+len(f.RGBA))
	pkt[0] = WireMagicCursor
	binary.LittleEndian.PutUint16(pkt[1:3], f.HotX)
	binary.LittleEndian.PutUint16(pkt[3:5], f.HotY)
	binary.LittleEndian.PutUint16(pkt[5:7], f.W)
	binary.LittleEndian.PutUint16(pkt[7:9], f.H)
	binary.LittleEndian.PutUint32(pkt[9:13], hash)
	if len(f.RGBA) > 0 {
		copy(pkt[CursorWireHeaderLen:], f.RGBA)
	}
	return pkt, nil
}

// DecodeCursorFrame parses and validates a 0x09 PULSE_CURSOR packet.
func DecodeCursorFrame(pkt []byte) (CursorFrame, error) {
	if len(pkt) < CursorWireHeaderLen {
		return CursorFrame{}, errors.New("v8-cursor: truncated 0x09 packet")
	}
	if pkt[0] != WireMagicCursor {
		return CursorFrame{}, errors.New("v8-cursor: unexpected magic byte")
	}
	f := CursorFrame{
		HotX: binary.LittleEndian.Uint16(pkt[1:3]),
		HotY: binary.LittleEndian.Uint16(pkt[3:5]),
		W:    binary.LittleEndian.Uint16(pkt[5:7]),
		H:    binary.LittleEndian.Uint16(pkt[7:9]),
		Hash: binary.LittleEndian.Uint32(pkt[9:13]),
		RGBA: pkt[CursorWireHeaderLen:],
	}
	if err := validateCursorGeometry(f.HotX, f.HotY, f.W, f.H, len(f.RGBA)); err != nil {
		return CursorFrame{}, err
	}
	return f, nil
}

func normToU16(v float64) uint16 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 65535
	}
	return uint16(math.Round(v * 65535.0))
}

func u16ToNorm(v uint16) float64 {
	return float64(v) / 65535.0
}

// EncodeBinaryMouseMove encodes a compact 5-byte 0x02 mouse move message.
func EncodeBinaryMouseMove(nx, ny float64) []byte {
	buf := make([]byte, 5)
	buf[0] = InputMagicMouseMove
	binary.LittleEndian.PutUint16(buf[1:3], normToU16(nx))
	binary.LittleEndian.PutUint16(buf[3:5], normToU16(ny))
	return buf
}

// EncodeBinaryMouseButton encodes a compact 7-byte 0x03 mouse button message.
func EncodeBinaryMouseButton(button byte, down bool, nx, ny float64) []byte {
	buf := make([]byte, 7)
	buf[0] = InputMagicMouseButton
	buf[1] = button
	if down {
		buf[2] = 1
	}
	binary.LittleEndian.PutUint16(buf[3:5], normToU16(nx))
	binary.LittleEndian.PutUint16(buf[5:7], normToU16(ny))
	return buf
}

// EncodeBinaryScroll encodes a 0x04 scroll message (6 bytes without position, 10 bytes with position).
func EncodeBinaryScroll(hasPos bool, isLines bool, nx, ny float64, dx, dy int16) []byte {
	size := 6
	var flags byte
	if hasPos {
		size = 10
		flags |= InputScrollFlagHasPos
	}
	if isLines {
		flags |= InputScrollFlagLines
	}
	buf := make([]byte, size)
	buf[0] = InputMagicScroll
	buf[1] = flags
	binary.LittleEndian.PutUint16(buf[2:4], uint16(dx))
	binary.LittleEndian.PutUint16(buf[4:6], uint16(dy))
	if hasPos {
		binary.LittleEndian.PutUint16(buf[6:8], normToU16(nx))
		binary.LittleEndian.PutUint16(buf[8:10], normToU16(ny))
	}
	return buf
}

// EncodeBinaryKey encodes a compact 6-byte 0x05 key down/up message with X11 keysym.
func EncodeBinaryKey(keysym uint32, down bool) []byte {
	buf := make([]byte, 6)
	buf[0] = InputMagicKey
	if down {
		buf[1] = 1
	}
	binary.LittleEndian.PutUint32(buf[2:6], keysym)
	return buf
}

// ParseBinaryInputMessage decodes compact binary 0x02/0x03/0x04/0x05 input frames
// into the canonical InputEvent envelope used by handleClientMessage.
func ParseBinaryInputMessage(data []byte) (InputEvent, bool) {
	if len(data) == 0 {
		return InputEvent{}, false
	}
	switch data[0] {
	case InputMagicMouseMove:
		if len(data) >= 17 {
			nx := math.Float64frombits(binary.LittleEndian.Uint64(data[1:9]))
			ny := math.Float64frombits(binary.LittleEndian.Uint64(data[9:17]))
			return InputEvent{Type: "m", X: nx, Y: ny}, true
		}
		if len(data) >= 5 {
			nx := u16ToNorm(binary.LittleEndian.Uint16(data[1:3]))
			ny := u16ToNorm(binary.LittleEndian.Uint16(data[3:5]))
			return InputEvent{Type: "m", X: nx, Y: ny}, true
		}
		return InputEvent{}, false

	case InputMagicMouseButton:
		if len(data) < 7 {
			return InputEvent{}, false
		}
		return InputEvent{
			Type:   "b",
			Button: data[1],
			Down:   data[2] != 0,
			X:      u16ToNorm(binary.LittleEndian.Uint16(data[3:5])),
			Y:      u16ToNorm(binary.LittleEndian.Uint16(data[5:7])),
		}, true

	case InputMagicScroll:
		if len(data) < 6 {
			return InputEvent{}, false
		}
		flags := data[1]
		dx := float64(int16(binary.LittleEndian.Uint16(data[2:4])))
		dy := float64(int16(binary.LittleEndian.Uint16(data[4:6])))
		if flags&InputScrollFlagLines != 0 {
			return InputEvent{Type: "w", DX: dx, DY: dy}, true
		}
		ev := InputEvent{Type: "wp", DX: dx, DY: dy}
		if flags&InputScrollFlagHasPos != 0 && len(data) >= 10 {
			ev.X = u16ToNorm(binary.LittleEndian.Uint16(data[6:8]))
			ev.Y = u16ToNorm(binary.LittleEndian.Uint16(data[8:10]))
		}
		return ev, true

	case InputMagicKey:
		if len(data) < 6 {
			return InputEvent{}, false
		}
		return InputEvent{
			Type:   "k",
			Down:   data[1] != 0,
			Keysym: binary.LittleEndian.Uint32(data[2:6]),
		}, true

	default:
		return InputEvent{}, false
	}
}
