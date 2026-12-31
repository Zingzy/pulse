package main

import (
	"encoding/binary"
	"errors"
	"math"
)

const (
	WireMagicV8     byte = 0x06
	WireHeaderLenV8      = 32

	FlagV8IsKey       byte = 0x01
	FlagV8IsPaintover byte = 0x02
	FlagV8Is444       byte = 0x04

	CodecHigh444   = "avc1.F40028"
	ProfileHigh444 = "high444"
	CodecHigh420   = "avc1.640028"
	ProfileHigh420 = "high"
	Chroma444      = "444"
	Chroma420      = "420"

	DefaultBaseCRF       float32 = 18.0
	DefaultMaxKbps       int     = 8000
	DefaultPreset        string  = "pulse-fast"
	MotionCRFBoost       float32 = 5.0
	DirtyLowThresholdPct float32 = 35.0
	DirtyHighThreshold   float32 = 50.0
	PaintoverCRF         float32 = 10.0
	PaintoverMinLastCRF  float32 = 12.0

	MinResizeWidth  = 320
	MaxResizeWidth  = 3840
	MinResizeHeight = 240
	MaxResizeHeight = 2160
)

// ClampResizeDimensions clamps width to [320..3840] even and height to [240..2160] even.
func ClampResizeDimensions(w, h int) (int, int) {
	if w < MinResizeWidth {
		w = MinResizeWidth
	} else if w > MaxResizeWidth {
		w = MaxResizeWidth
	}
	if h < MinResizeHeight {
		h = MinResizeHeight
	} else if h > MaxResizeHeight {
		h = MaxResizeHeight
	}
	w &^= 1
	h &^= 1
	return w, h
}

// V8FrameHeader represents the exact 32-byte little-endian wire protocol 0x06 header.
//
// Layout:
//   [0]     magic        = 0x06
//   [1]     flags        (0x01=isKey, 0x02=isPaintover, 0x04=is444)
//   [2..4]  width        (u16 LE)
//   [4..6]  height       (u16 LE)
//   [6..10] epoch        (u32 LE)
//   [10..14] fid         (u32 LE)
//   [14..22] serverPtsUs (u64 LE)
//   [22..26] grabConvUs  (u32 LE)
//   [26..30] encUs       (u32 LE)
//   [30..32] crfQ4       (u16 LE, uint16(round(crf * 16)))
//   [32..]  Annex-B H.264 access unit bytes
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

// ComputeAdaptiveCRF computes the content-adaptive High 4:4:4 CRF and ROI flag:
//   - dirty_pct < 35%:  crf = baseCRF + flowDelta, useROI = true (-2.0f on dirty MBs)
//   - 35% <= dirty < 50%: smooth linear blend from baseCRF to baseCRF+5.0, useROI = false
//   - dirty_pct >= 50%: crf = baseCRF + 5.0 + flowDelta, useROI = false (quant_offsets = NULL)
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

// HelloMessage is sent as JSON immediately upon /ws connect.
type HelloMessage struct {
	Type       string `json:"t"`
	Codec      string `json:"codec"`
	Profile    string `json:"profile"`
	Chroma     string `json:"chroma"`
	W          int    `json:"w"`
	H          int    `json:"h"`
	FPS        int    `json:"fps"`
	Audio      bool   `json:"audio"`
	AllowInput bool   `json:"allow_input"`
}

// ClipboardMessage is pushed as JSON on /ws when host clipboard content changes.
type ClipboardMessage struct {
	Type string `json:"t"`
	Text string `json:"text"`
}

// ScrollAckMessage reconciles client-side 120 Hz Scroll Timewarp once a frame reflecting
// the injected wheel delta is dispatched. Matches pulse-video-worker.js (`t: "scrollAck"`).
type ScrollAckMessage struct {
	Type      string  `json:"t"`
	ScrollSeq uint64  `json:"scrollSeq"`
	Seq       uint64  `json:"seq"`
	ActualDx  float64 `json:"actualDx"`
	ActualDy  float64 `json:"actualDy"`
	DX        float64 `json:"dx"`
	DY        float64 `json:"dy"`
	Rect      []int   `json:"rect,omitempty"`
	Moved     *bool   `json:"moved,omitempty"`
}

// InputEvent is the client-to-server JSON control/input envelope on /ws and WebTransport.
type InputEvent struct {
	Type      string   `json:"t"`
	TS        float64  `json:"ts,omitempty"`
	Epoch     uint32   `json:"ep,omitempty"`
	EpochAlt  uint32   `json:"epoch,omitempty"`
	Fid       uint32   `json:"fid,omitempty"`
	FrameID   uint32   `json:"frame_id,omitempty"`
	AckedFid  uint32   `json:"acked_fid,omitempty"`
	Force     bool     `json:"force,omitempty"`
	H264444   *bool    `json:"h264_444,omitempty"`
	Codecs    []string `json:"codecs,omitempty"`
	ScrollSeq uint64   `json:"scrollSeq,omitempty"`
	Seq       uint64   `json:"seq,omitempty"`
	X         float64  `json:"x,omitempty"`
	Y         float64  `json:"y,omitempty"`
	Button    byte     `json:"b,omitempty"`
	Down      bool     `json:"d,omitempty"`
	DX        float64  `json:"dx,omitempty"`
	DY        float64  `json:"dy,omitempty"`
	Keysym    uint32   `json:"ks,omitempty"`
	Text      string   `json:"text,omitempty"`
	W         int      `json:"w,omitempty"`
	H         int      `json:"h,omitempty"`
	Width     int      `json:"width,omitempty"`
	Height    int      `json:"height,omitempty"`
	DPR       float64  `json:"dpr,omitempty"`
	Clip      string   `json:"clip,omitempty"`
}

// Negotiates444 resolves client chroma capability from caps / client_hello messages.
// Returns (supports444, hasCapability).
func (e InputEvent) Negotiates444() (bool, bool) {
	if e.H264444 != nil {
		return *e.H264444, true
	}
	if len(e.Codecs) > 0 {
		for _, c := range e.Codecs {
			lc := toLowerASCII(c)
			if hasPrefixASCII(lc, "avc1.f4") || hasPrefixASCII(lc, "hvc1.4") {
				return true, true
			}
		}
		return false, true
	}
	return true, false
}

func toLowerASCII(s string) string {
	b := []byte(s)
	for i, ch := range b {
		if ch >= 'A' && ch <= 'Z' {
			b[i] = ch + ('a' - 'A')
		}
	}
	return string(b)
}

func hasPrefixASCII(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// EffectiveScrollSeq returns the scroll sequence number from either scrollSeq or seq.
func (e InputEvent) EffectiveScrollSeq() uint64 {
	if e.ScrollSeq > 0 {
		return e.ScrollSeq
	}
	return e.Seq
}

// EffectiveAckedFid returns the last acked frame ID carried by nack/kf recovery requests.
func (e InputEvent) EffectiveAckedFid() uint32 {
	if e.AckedFid > 0 {
		return e.AckedFid
	}
	if e.Fid > 0 {
		return e.Fid
	}
	return e.FrameID
}

// ResizeDimensions returns the requested width and height from either w/h or width/height.
func (e InputEvent) ResizeDimensions() (int, int) {
	w := e.W
	if w <= 0 {
		w = e.Width
	}
	h := e.H
	if h <= 0 {
		h = e.Height
	}
	return w, h
}

// ClipboardText returns the clipboard payload from either text or clip.
func (e InputEvent) ClipboardText() string {
	if e.Text != "" {
		return e.Text
	}
	return e.Clip
}
