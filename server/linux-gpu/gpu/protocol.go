package gpu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// WireMagicV8 and WireHeaderLenV8 define the exact 32-byte little-endian binary frame header
	// shared byte-for-byte with pulse-v8-gpu, Linux v8-daemon, and viewer.js.
	WireMagicV8     byte = 0x06
	WireHeaderLenV8      = 32

	FlagV8IsKey       byte = 0x01
	FlagV8IsPaintover byte = 0x02
	FlagV8Is444       byte = 0x04
	FlagV8IsHEVC      byte = 0x08

	// Aliases matching concise protocol naming across Pulse host modules.
	FlagIsKey       byte = FlagV8IsKey
	FlagIsPaintover byte = FlagV8IsPaintover
	FlagIs444       byte = FlagV8Is444
	FlagIsHEVC      byte = FlagV8IsHEVC

	CodecH264HighHW      = "avc1.640028"
	ProfileH264HighHW    = "high-hw"
	CodecH264High444HW   = "avc1.F40033"
	ProfileH264High444HW = "high444-hw"

	CodecHEVCHW      = "hvc1.1.6.L120.90"
	ProfileHEVCHW    = "hevc-hw"
	CodecHEVC444HW   = "hvc1.4.10.L120.90"
	ProfileHEVC444HW = "hevc444-hw"

	DefaultBaseCRF     float32 = 18.0
	DefaultBitrateKbps int     = 8000
	DefaultMaxKbps     int     = 12000
	MinBitrateKbps     int     = 800
)

// V8FrameHeader represents the exact 32-byte little-endian wire protocol 0x06 header
// shared with pulse-v8-gpu and pulse-video-worker.js.
//
// Layout:
//
//	[0]      magic        = 0x06
//	[1]      flags        (0x01=isKey, 0x02=isPaintover, 0x04=is444, 0x08=isHEVC)
//	[2..4]   width        (u16 LE)
//	[4..6]   height       (u16 LE)
//	[6..10]  epoch        (u32 LE)
//	[10..14] fid          (u32 LE)
//	[14..22] serverPtsUs  (u64 LE)
//	[22..26] grabConvUs   (u32 LE)
//	[26..30] encUs        (u32 LE)
//	[30..32] crfQ4        (u16 LE, uint16(round(crf * 16)))
//	[32..]   Annex-B H.264/HEVC access unit bytes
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

// BuildV8Flags constructs the 0x06 header flags byte from frame attributes.
func BuildV8Flags(isKey, isPaintover, is444, isHEVC bool) byte {
	var flags byte
	if isKey {
		flags |= FlagIsKey
	}
	if isPaintover {
		flags |= FlagIsPaintover
	}
	if is444 {
		flags |= FlagIs444
	}
	if isHEVC {
		flags |= FlagIsHEVC
	}
	return flags
}

// EncodeCRFQ4 encodes a floating-point CRF into unsigned Q4 fixed-point (round(crf * 16)).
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

// DecodeCRFQ4 decodes unsigned Q4 fixed-point CRF back to float32.
func DecodeCRFQ4(q4 uint16) float32 {
	return float32(q4) / 16.0
}

// EncodeV8Header writes the 32-byte little-endian 0x06 frame header into dst.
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

// EncodeV8Frame constructs a complete wire 0x06 packet (32-byte header + Annex-B payload).
func EncodeV8Frame(hdr V8FrameHeader, annexB []byte) []byte {
	hdr.Magic = WireMagicV8
	pkt := make([]byte, WireHeaderLenV8+len(annexB))
	_ = EncodeV8Header(pkt[:WireHeaderLenV8], hdr)
	if len(annexB) > 0 {
		copy(pkt[WireHeaderLenV8:], annexB)
	}
	return pkt
}

// EncodeFramePacket packs a CapturedFrame + EncodedFrame pair into a wire 0x06 packet.
func EncodeFramePacket(epoch, frameID uint32, captured *CapturedFrame, encoded *EncodedFrame) ([]byte, error) {
	if captured == nil || encoded == nil {
		return nil, errors.New("v8: nil captured or encoded frame")
	}
	if captured.Width <= 0 || captured.Height <= 0 ||
		captured.Width > math.MaxUint16 || captured.Height > math.MaxUint16 {
		return nil, fmt.Errorf("v8: frame dimensions %dx%d out of uint16 range", captured.Width, captured.Height)
	}
	ptsUs := encoded.PtsUs
	if ptsUs == 0 {
		ptsUs = captured.PtsUs
	}
	hdr := V8FrameHeader{
		Magic:       WireMagicV8,
		Flags:       BuildV8Flags(encoded.IsKeyframe, false, encoded.Is444, encoded.IsHEVC),
		Width:       uint16(captured.Width),
		Height:      uint16(captured.Height),
		Epoch:       epoch,
		FrameID:     frameID,
		ServerPtsUs: ptsUs,
		GrabConvUs:  captured.GrabUs + captured.ConvertUs,
		EncUs:       encoded.EncodeUs,
		CRFQ4:       EncodeCRFQ4(encoded.EffectiveCRF),
	}
	return EncodeV8Frame(hdr, encoded.Data), nil
}

// DecodeV8Header parses a wire 0x06 packet and returns the header and Annex-B payload slice.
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
		{idc: 0x28, maxFS: 8192, maxMBPS: 245760},
		{idc: 0x2A, maxFS: 8704, maxMBPS: 522240},
		{idc: 0x32, maxFS: 22080, maxMBPS: 589824},
		{idc: 0x33, maxFS: 36864, maxMBPS: 983040},
		{idc: 0x34, maxFS: 36864, maxMBPS: 2073600},
		{idc: 0x3C, maxFS: 139264, maxMBPS: 4177920},
		{idc: 0x3D, maxFS: 139264, maxMBPS: 8355840},
		{idc: 0x3E, maxFS: 139264, maxMBPS: 16711680},
	}
	for _, lv := range levels {
		if fs <= lv.maxFS && mbps <= lv.maxMBPS {
			return lv.idc
		}
	}
	return 0x3E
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
		{idc: 120, maxLumaPs: 2228224, maxLumaSr: 66846720},
		{idc: 123, maxLumaPs: 2228224, maxLumaSr: 133693440},
		{idc: 150, maxLumaPs: 8912896, maxLumaSr: 267386880},
		{idc: 153, maxLumaPs: 8912896, maxLumaSr: 534773760},
		{idc: 156, maxLumaPs: 8912896, maxLumaSr: 1069547520},
		{idc: 180, maxLumaPs: 35651584, maxLumaSr: 1069547520},
		{idc: 183, maxLumaPs: 35651584, maxLumaSr: 2139095040},
		{idc: 186, maxLumaPs: 35651584, maxLumaSr: 4278190080},
	}
	for _, lv := range levels {
		if lumaPs <= lv.maxLumaPs && lumaSr <= lv.maxLumaSr {
			return lv.idc
		}
	}
	return 186
}

// CodecInfoForStream returns the spec-accurate WebCodecs codec string and profile label
// matching pulse-v8-gpu byte-for-byte.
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

// HelloMessage is sent as JSON immediately upon /ws or /wt connect, matching pulse-v8-gpu.
type HelloMessage struct {
	Type       string `json:"t"`
	Codec      string `json:"codec"`
	Profile    string `json:"profile"`
	Chroma     string `json:"chroma,omitempty"`
	W          int    `json:"w"`
	H          int    `json:"h"`
	FPS        int    `json:"fps"`
	AllowInput bool   `json:"allow_input,omitempty"`
}

// Annex-B NAL unit types for H.264 (ITU-T H.264 Table 7-1) and HEVC (ITU-T H.265 Table 7-1).
const (
	H264NALSlice    uint8 = 1
	H264NALIDR      uint8 = 5
	H264NALSEI      uint8 = 6
	H264NALSPS      uint8 = 7
	H264NALPPS      uint8 = 8
	H264NALAUD      uint8 = 9
	H264ProfileHigh uint8 = 100
	H264Profile444  uint8 = 244

	HEVCNALTrailR  uint8 = 1
	HEVCNALIDRWRAD uint8 = 19
	HEVCNALIDRNLP  uint8 = 20
	HEVCNALCRA     uint8 = 21
	HEVCNALVPS     uint8 = 32
	HEVCNALSPS     uint8 = 33
	HEVCNALPPS     uint8 = 34
)

// NALUnit describes one NAL unit parsed out of an Annex-B bitstream.
type NALUnit struct {
	Offset       int
	StartCodeLen int
	Type         uint8
	Payload      []byte
}

// AnnexBParamSets summarizes parameter sets and keyframe/chroma traits extracted from an Annex-B AU.
type AnnexBParamSets struct {
	Codec           FrameCodec
	VPS             []byte
	SPS             []byte
	PPS             []byte
	HasIDR          bool
	H264ProfileIDC  uint8
	H264LevelIDC    uint8
	ChromaFormatIDC uint8
	HEVCProfileIDC  uint8
	NALCount        int
}

// ParseAnnexBNALs splits an Annex-B (0x000001 or 0x00000001) bitstream into individual NAL units.
func ParseAnnexBNALs(bitstream []byte, codec FrameCodec) []NALUnit {
	n := len(bitstream)
	type scPos struct {
		start int
		scLen int
	}
	positions := []scPos{}

	for i := 0; i+3 <= n; {
		if bitstream[i] == 0x00 && bitstream[i+1] == 0x00 {
			if i+4 <= n && bitstream[i+2] == 0x00 && bitstream[i+3] == 0x01 {
				positions = append(positions, scPos{start: i, scLen: 4})
				i += 4
				continue
			}
			if bitstream[i+2] == 0x01 {
				positions = append(positions, scPos{start: i, scLen: 3})
				i += 3
				continue
			}
		}
		i++
	}

	units := make([]NALUnit, 0, len(positions))
	for idx, p := range positions {
		payloadStart := p.start + p.scLen
		payloadEnd := n
		if idx+1 < len(positions) {
			payloadEnd = positions[idx+1].start
		}
		if payloadStart >= payloadEnd {
			continue
		}
		payload := bitstream[payloadStart:payloadEnd]
		var nalType uint8
		if codec == CodecTypeHEVC {
			nalType = (payload[0] >> 1) & 0x3F
		} else {
			nalType = payload[0] & 0x1F
		}
		units = append(units, NALUnit{
			Offset:       p.start,
			StartCodeLen: p.scLen,
			Type:         nalType,
			Payload:      payload,
		})
	}
	return units
}

// ExtractAnnexBParamSets extracts SPS/PPS (and HEVC VPS), detects keyframes, and inspects
// H.264/HEVC SPS headers for profile_idc and chroma_format_idc (4:2:0 vs 4:4:4).
func ExtractAnnexBParamSets(bitstream []byte, codec FrameCodec) AnnexBParamSets {
	units := ParseAnnexBNALs(bitstream, codec)
	out := AnnexBParamSets{
		Codec:    codec,
		NALCount: len(units),
	}

	for _, u := range units {
		if codec == CodecTypeHEVC {
			switch u.Type {
			case HEVCNALVPS:
				out.VPS = append([]byte(nil), u.Payload...)
			case HEVCNALSPS:
				out.SPS = append([]byte(nil), u.Payload...)
				parseHEVCSPSHeader(u.Payload, &out)
			case HEVCNALPPS:
				out.PPS = append([]byte(nil), u.Payload...)
			case HEVCNALIDRWRAD, HEVCNALIDRNLP, HEVCNALCRA:
				out.HasIDR = true
			}
			continue
		}

		switch u.Type {
		case H264NALSPS:
			out.SPS = append([]byte(nil), u.Payload...)
			parseH264SPSHeader(u.Payload, &out)
		case H264NALPPS:
			out.PPS = append([]byte(nil), u.Payload...)
		case H264NALIDR:
			out.HasIDR = true
		}
	}
	return out
}

func removeEmulationPrevention(nal []byte) []byte {
	rbsp := make([]byte, 0, len(nal))
	zeros := 0
	for _, b := range nal {
		if zeros == 2 && b == 0x03 {
			zeros = 0
			continue
		}
		rbsp = append(rbsp, b)
		if b == 0x00 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return rbsp
}

type bitReader struct {
	data   []byte
	bitPos int
}

func (r *bitReader) readBits(n int) (uint32, bool) {
	if n == 0 {
		return 0, true
	}
	if r.bitPos+n > len(r.data)*8 {
		return 0, false
	}
	var val uint32
	for range n {
		byteIdx := r.bitPos >> 3
		bitIdx := 7 - (r.bitPos & 7)
		val = (val << 1) | uint32((r.data[byteIdx]>>bitIdx)&1)
		r.bitPos++
	}
	return val, true
}

func (r *bitReader) readUE() (uint32, bool) {
	leadingZeros := 0
	for {
		bit, ok := r.readBits(1)
		if !ok {
			return 0, false
		}
		if bit == 1 {
			break
		}
		leadingZeros++
		if leadingZeros > 31 {
			return 0, false
		}
	}
	if leadingZeros == 0 {
		return 0, true
	}
	suffix, ok := r.readBits(leadingZeros)
	if !ok {
		return 0, false
	}
	return (uint32(1) << leadingZeros) - 1 + suffix, true
}

func parseH264SPSHeader(nal []byte, out *AnnexBParamSets) {
	if len(nal) < 4 {
		return
	}
	rbsp := removeEmulationPrevention(nal[1:])
	if len(rbsp) < 3 {
		return
	}
	out.H264ProfileIDC = rbsp[0]
	out.H264LevelIDC = rbsp[2]
	// Profiles with high chroma_format_idc field present in SPS per ITU-T H.264 7.3.2.1.1.
	hasChromaField := out.H264ProfileIDC == 100 || out.H264ProfileIDC == 110 ||
		out.H264ProfileIDC == 122 || out.H264ProfileIDC == 244 ||
		out.H264ProfileIDC == 44 || out.H264ProfileIDC == 83 ||
		out.H264ProfileIDC == 86 || out.H264ProfileIDC == 118 ||
		out.H264ProfileIDC == 128
	if !hasChromaField {
		out.ChromaFormatIDC = 1
		return
	}
	br := bitReader{data: rbsp[3:]}
	if _, ok := br.readUE(); !ok {
		return
	}
	chroma, ok := br.readUE()
	if ok {
		out.ChromaFormatIDC = uint8(chroma)
	}
}

func parseHEVCSPSHeader(nal []byte, out *AnnexBParamSets) {
	// HEVC NAL header is 2 bytes; profile_tier_level starts at bit 8 of RBSP.
	if len(nal) < 15 {
		return
	}
	rbsp := removeEmulationPrevention(nal[2:])
	if len(rbsp) < 13 {
		return
	}
	// Byte 0: sps_video_parameter_set_id(4), sps_max_sub_layers_minus1(3), sps_temporal_id_nesting_flag(1)
	// Byte 1: general_profile_space(2), general_tier_flag(1), general_profile_idc(5)
	out.HEVCProfileIDC = rbsp[1] & 0x1F
	// Byte 12: general_level_idc (level * 30).
	// Next bits after profile_tier_level (1 + 12 bytes = 13 bytes when max_sub_layers_minus1 == 0):
	// sps_seq_parameter_set_id (ue), chroma_format_idc (ue).
	maxSubLayersMinus1 := (rbsp[0] >> 1) & 0x07
	if maxSubLayersMinus1 == 0 && len(rbsp) > 13 {
		br := bitReader{data: rbsp[13:]}
		if _, ok := br.readUE(); ok {
			if chroma, ok := br.readUE(); ok {
				out.ChromaFormatIDC = uint8(chroma)
			}
		}
	}
}
