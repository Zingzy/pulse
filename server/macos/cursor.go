package main

import (
	"encoding/binary"
	"math"
	"sync"
	"time"
)

const (
	// CursorCaptureMaxDim caps captured hardware cursor bitmaps to <= 128x128
	// so CSS url(data:image/png;base64,...) works cleanly in every browser.
	CursorCaptureMaxDim = 128

	// DefaultCursorPollInterval polls cursor shape transitions at 30 Hz while viewers are connected.
	DefaultCursorPollInterval = time.Second / 30
)

// CursorSample holds one captured straight (unpremultiplied) RGBA8888 cursor shape.
type CursorSample struct {
	HotX uint16
	HotY uint16
	W    uint16
	H    uint16
	RGBA []byte
}

// CursorProvider captures the current OS or synthetic cursor image in straight RGBA8888.
type CursorProvider interface {
	Available() bool
	Capture() (CursorSample, bool, error)
	Close() error
}

// CursorDedupStats reports cursor transmission and deduplication counters.
type CursorDedupStats struct {
	Sent     uint64
	Deduped  uint64
	LastHash uint32
}

// ClampCursorDimensions scales (w, h) to fit within maxDim while preserving aspect ratio,
// and scales (hotX, hotY) proportionally, clamped strictly to [0, outW-1] x [0, outH-1].
func ClampCursorDimensions(w, h, hotX, hotY, maxDim int) (outW, outH, outHotX, outHotY uint16) {
	if w <= 0 || h <= 0 || maxDim <= 0 {
		return 0, 0, 0, 0
	}
	ow, oh := w, h
	if ow > maxDim || oh > maxDim {
		longest := ow
		if oh > longest {
			longest = oh
		}
		scale := float64(maxDim) / float64(longest)
		ow = int(math.Round(float64(ow) * scale))
		oh = int(math.Round(float64(oh) * scale))
		if ow < 1 {
			ow = 1
		}
		if oh < 1 {
			oh = 1
		}
		if ow > maxDim {
			ow = maxDim
		}
		if oh > maxDim {
			oh = maxDim
		}
	}
	sx := float64(ow) / float64(w)
	sy := float64(oh) / float64(h)
	hx := int(math.Round(float64(hotX) * sx))
	hy := int(math.Round(float64(hotY) * sy))
	if hx < 0 {
		hx = 0
	}
	if hx >= ow {
		hx = ow - 1
	}
	if hy < 0 {
		hy = 0
	}
	if hy >= oh {
		hy = oh - 1
	}
	return uint16(ow), uint16(oh), uint16(hx), uint16(hy)
}

func downscaleCursorRGBA(src []byte, srcW, srcH, dstW, dstH int) []byte {
	if srcW == dstW && srcH == dstH {
		out := make([]byte, len(src))
		copy(out, src)
		return out
	}
	out := make([]byte, dstW*dstH*4)
	for y := 0; y < dstH; y++ {
		sy := (y * srcH) / dstH
		if sy >= srcH {
			sy = srcH - 1
		}
		for x := 0; x < dstW; x++ {
			sx := (x * srcW) / dstW
			if sx >= srcW {
				sx = srcW - 1
			}
			sOff := (sy*srcW + sx) * 4
			dOff := (y*dstW + x) * 4
			out[dOff+0] = src[sOff+0]
			out[dOff+1] = src[sOff+1]
			out[dOff+2] = src[sOff+2]
			out[dOff+3] = src[sOff+3]
		}
	}
	return out
}

// CursorDeduplicator hashes straight RGBA cursor bitmaps with FNV-1a 32-bit so
// unchanged cursor shapes are never re-encoded or re-transmitted.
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
	if len(rgba) == 0 {
		return nil, 0, false, nil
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

func (d *CursorDeduplicator) LastHash() uint32 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastHash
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

// CursorPlane polls a CursorProvider and emits 0x09 PULSE_CURSOR binary packets
// only when the cursor shape, dimensions, or hotspot actually change.
type CursorPlane struct {
	mu       sync.Mutex
	provider CursorProvider
	dedup    *CursorDeduplicator
	closed   bool
}

func NewCursorPlaneWithProvider(provider CursorProvider) *CursorPlane {
	return &CursorPlane{
		provider: provider,
		dedup:    NewCursorDeduplicator(),
	}
}

func (p *CursorPlane) Available() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	prov := p.provider
	closed := p.closed
	p.mu.Unlock()
	return !closed && prov != nil && prov.Available()
}

// Poll captures the current cursor shape, enforces <= 128x128 bounds, deduplicates
// by FNV-1a hash + geometry, and returns a 0x09 wire packet only on shape transitions.
func (p *CursorPlane) Poll() ([]byte, bool, error) {
	if p == nil {
		return nil, false, nil
	}
	p.mu.Lock()
	prov := p.provider
	closed := p.closed
	p.mu.Unlock()
	if closed || prov == nil || !prov.Available() {
		return nil, false, nil
	}

	sample, ok, err := prov.Capture()
	if err != nil || !ok {
		return nil, false, err
	}
	if sample.W == 0 || sample.H == 0 || len(sample.RGBA) != int(sample.W)*int(sample.H)*4 {
		return nil, false, nil
	}

	w, h, hx, hy := ClampCursorDimensions(int(sample.W), int(sample.H), int(sample.HotX), int(sample.HotY), CursorCaptureMaxDim)
	if w == 0 || h == 0 {
		return nil, false, nil
	}
	rgba := sample.RGBA
	if w != sample.W || h != sample.H {
		rgba = downscaleCursorRGBA(sample.RGBA, int(sample.W), int(sample.H), int(w), int(h))
	}

	pkt, _, changed, err := p.dedup.EncodeIfChanged(hx, hy, w, h, rgba)
	return pkt, changed, err
}

func (p *CursorPlane) LastPacket() []byte {
	if p == nil {
		return nil
	}
	return p.dedup.LastPacket()
}

func (p *CursorPlane) LastHash() uint32 {
	if p == nil {
		return 0
	}
	return p.dedup.LastHash()
}

func (p *CursorPlane) DedupStats() CursorDedupStats {
	if p == nil {
		return CursorDedupStats{}
	}
	return p.dedup.Stats()
}

func (p *CursorPlane) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	prov := p.provider
	p.mu.Unlock()
	if prov != nil {
		return prov.Close()
	}
	return nil
}

func cursorPacketHash(pkt []byte) uint32 {
	if len(pkt) < CursorWireHeaderLen || pkt[0] != WireMagicCursor {
		return 0
	}
	return binary.LittleEndian.Uint32(pkt[9:13])
}

// DemoCursorProvider emits a crisp deterministic 24x24 arrow cursor RGBA bitmap
// for off-screen --demo streaming and browser E2E verification without reading OS state.
type DemoCursorProvider struct {
	sample CursorSample
}

func NewDemoCursorProvider() *DemoCursorProvider {
	const w, h = 24, 24
	rgba := make([]byte, w*h*4)
	setPx := func(x, y int, r, g, b, a uint8) {
		if x < 0 || x >= w || y < 0 || y >= h {
			return
		}
		off := (y*w + x) * 4
		rgba[off+0] = r
		rgba[off+1] = g
		rgba[off+2] = b
		rgba[off+3] = a
	}
	// Clean triangular pointer with white outline and dark fill (hotspot at 2,2).
	for y := 2; y <= 19; y++ {
		span := (y - 2) * 11 / 17
		if y > 14 {
			span = 19 - y + 3
		}
		for x := 2; x <= 2+span; x++ {
			edge := x == 2 || x == 2+span || y == 2 || y == 19
			if edge {
				setPx(x, y, 255, 255, 255, 255)
			} else {
				setPx(x, y, 16, 20, 28, 255)
			}
		}
	}
	return &DemoCursorProvider{
		sample: CursorSample{
			HotX: 2,
			HotY: 2,
			W:    w,
			H:    h,
			RGBA: rgba,
		},
	}
}

func (d *DemoCursorProvider) Available() bool { return true }

func (d *DemoCursorProvider) Capture() (CursorSample, bool, error) {
	return d.sample, true, nil
}

func (d *DemoCursorProvider) Close() error { return nil }
