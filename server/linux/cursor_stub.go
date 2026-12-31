//go:build !linux || !cgo

package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"sync"
)

const (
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
)

var hideRemoteCursorFlag = flag.Bool(
	"hide-remote-cursor",
	true,
	"hide remote X11 cursor via XFixesHideCursor when using the 0x09 hardware cursor plane",
)

// HideRemoteCursorFlag reports whether --hide-remote-cursor was enabled on the CLI.
func HideRemoteCursorFlag() bool {
	return hideRemoteCursorFlag != nil && *hideRemoteCursorFlag
}

// CursorFrame represents a decoded 0x09 PULSE_CURSOR shape packet.
type CursorFrame struct {
	HotX uint16
	HotY uint16
	W    uint16
	H    uint16
	Hash uint32
	RGBA []byte
}

// CursorDedupStats tracks transmitted vs deduplicated cursor shapes.
type CursorDedupStats struct {
	Sent     uint64
	Deduped  uint64
	LastHash uint32
}

// HashCursorRGBA computes the fast FNV-1a 32-bit hash over cursor RGBA bytes.
func HashCursorRGBA(rgba []byte) uint32 {
	h := cursorFNVOffset32
	for _, b := range rgba {
		h ^= uint32(b)
		h *= cursorFNVPrime32
	}
	return h
}

// UnpremultiplyARGBToRGBA converts XFixes premultiplied ARGB32 pixels into straight RGBA8888.
func UnpremultiplyARGBToRGBA(argb []uint32, dst []byte) []byte {
	need := len(argb) * 4
	if cap(dst) < need {
		dst = make([]byte, need)
	} else {
		dst = dst[:need]
	}
	for i, px := range argb {
		a := uint8(px >> 24)
		r := uint8(px >> 16)
		g := uint8(px >> 8)
		b := uint8(px)
		if a == 0 {
			r, g, b = 0, 0, 0
		} else if a < 255 {
			r = uint8(min(255, (int(r)*255+int(a)/2)/int(a)))
			g = uint8(min(255, (int(g)*255+int(a)/2)/int(a)))
			b = uint8(min(255, (int(b)*255+int(a)/2)/int(a)))
		}
		off := i * 4
		dst[off+0] = r
		dst[off+1] = g
		dst[off+2] = b
		dst[off+3] = a
	}
	return dst
}

func validateCursorGeometry(hotX, hotY, w, h uint16, rgbaLen int) error {
	if w == 0 || h == 0 || w > CursorMaxDim || h > CursorMaxDim {
		return errors.New("v8-cursor: invalid cursor dimensions")
	}
	if hotX >= w || hotY >= h {
		return errors.New("v8-cursor: hotspot out of bounds")
	}
	wantLen := int(w) * int(h) * 4
	if rgbaLen != wantLen {
		return errors.New("v8-cursor: RGBA payload size mismatch")
	}
	return nil
}

// EncodeCursorFrame packs a 0x09 PULSE_CURSOR frame. If Hash is 0, FNV-1a(RGBA) is computed.
func EncodeCursorFrame(f CursorFrame) ([]byte, error) {
	if err := validateCursorGeometry(f.HotX, f.HotY, f.W, f.H, len(f.RGBA)); err != nil {
		return nil, err
	}
	hash := f.Hash
	if hash == 0 {
		hash = HashCursorRGBA(f.RGBA)
	}
	pkt := make([]byte, CursorWireHeaderLen+len(f.RGBA))
	pkt[0] = WireMagicCursor
	binary.LittleEndian.PutUint16(pkt[1:3], f.HotX)
	binary.LittleEndian.PutUint16(pkt[3:5], f.HotY)
	binary.LittleEndian.PutUint16(pkt[5:7], f.W)
	binary.LittleEndian.PutUint16(pkt[7:9], f.H)
	binary.LittleEndian.PutUint32(pkt[9:13], hash)
	copy(pkt[CursorWireHeaderLen:], f.RGBA)
	return pkt, nil
}

// DecodeCursorFrame parses and validates a 0x09 PULSE_CURSOR wire packet.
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

// CursorDeduplicator hashes cursor shapes with FNV-1a so unchanged icons are never re-transmitted.
type CursorDeduplicator struct {
	mu       sync.Mutex
	hasLast  bool
	lastHash uint32
	lastW    uint16
	lastH    uint16
	lastHotX uint16
	lastHotY uint16
	lastPkt  []byte
	sent     uint64
	deduped  uint64
}

func NewCursorDeduplicator() *CursorDeduplicator {
	return &CursorDeduplicator{}
}

func (d *CursorDeduplicator) EncodeIfChanged(hotX, hotY, w, h uint16, rgba []byte) ([]byte, uint32, bool, error) {
	if err := validateCursorGeometry(hotX, hotY, w, h, len(rgba)); err != nil {
		return nil, 0, false, err
	}
	hash := HashCursorRGBA(rgba)

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hasLast && d.lastHash == hash && d.lastW == w && d.lastH == h && d.lastHotX == hotX && d.lastHotY == hotY {
		d.deduped++
		return nil, hash, false, nil
	}

	pkt, err := EncodeCursorFrame(CursorFrame{
		HotX: hotX,
		HotY: hotY,
		W:    w,
		H:    h,
		Hash: hash,
		RGBA: rgba,
	})
	if err != nil {
		return nil, 0, false, err
	}
	d.hasLast = true
	d.lastHash = hash
	d.lastW = w
	d.lastH = h
	d.lastHotX = hotX
	d.lastHotY = hotY
	d.lastPkt = pkt
	d.sent++
	return pkt, hash, true, nil
}

func (d *CursorDeduplicator) LastPacket() []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.lastPkt) == 0 {
		return nil
	}
	cp := make([]byte, len(d.lastPkt))
	copy(cp, d.lastPkt)
	return cp
}

func (d *CursorDeduplicator) Stats() CursorDedupStats {
	d.mu.Lock()
	defer d.mu.Unlock()
	return CursorDedupStats{
		Sent:     d.sent,
		Deduped:  d.deduped,
		LastHash: d.lastHash,
	}
}

func (d *CursorDeduplicator) Reset() {
	d.mu.Lock()
	d.hasLast = false
	d.lastHash = 0
	d.lastW = 0
	d.lastH = 0
	d.lastHotX = 0
	d.lastHotY = 0
	d.lastPkt = nil
	d.mu.Unlock()
}

// CursorPlane is a safe no-op stub on non-Linux / non-CGO hosts.
type CursorPlane struct {
	mu         sync.Mutex
	dedup      *CursorDeduplicator
	hideRemote bool
}

func NewCursorPlane(display string, hideRemote bool) *CursorPlane {
	_ = display
	return &CursorPlane{
		dedup:      NewCursorDeduplicator(),
		hideRemote: hideRemote,
	}
}

func (p *CursorPlane) Available() bool {
	return false
}

func (p *CursorPlane) HideRemote() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return false
}

func (p *CursorPlane) SetHidden(hide bool) error {
	p.mu.Lock()
	p.hideRemote = hide
	p.mu.Unlock()
	return nil
}

func (p *CursorPlane) Poll() ([]byte, bool, error) {
	return nil, false, nil
}

func (p *CursorPlane) LastPacket() []byte {
	return p.dedup.LastPacket()
}

func (p *CursorPlane) DedupStats() CursorDedupStats {
	return p.dedup.Stats()
}

func (p *CursorPlane) Close() error {
	return nil
}
