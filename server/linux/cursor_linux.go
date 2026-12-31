//go:build linux && cgo

package main

/*
#cgo LDFLAGS: -lX11 -lXfixes
#include <stdlib.h>
#include <stdint.h>
#include <X11/Xlib.h>
#include <X11/extensions/Xfixes.h>

typedef struct {
	Display *dpy;
	Window   root;
	int      xfixes_available;
	int      xfixes_can_hide;
	int      xfixes_event_base;
	int      hidden;
	unsigned long last_serial;
} PulseCursorCtx;

static PulseCursorCtx *pulse_cursor_open(const char *display_name, int hide_remote) {
	Display *dpy = XOpenDisplay((display_name && display_name[0]) ? display_name : NULL);
	if (!dpy) {
		return NULL;
	}
	PulseCursorCtx *ctx = (PulseCursorCtx *)calloc(1, sizeof(PulseCursorCtx));
	if (!ctx) {
		XCloseDisplay(dpy);
		return NULL;
	}
	ctx->dpy = dpy;
	ctx->root = DefaultRootWindow(dpy);

	int ev_base = 0, err_base = 0;
	if (XFixesQueryExtension(dpy, &ev_base, &err_base)) {
		int major = 4, minor = 0;
		if (XFixesQueryVersion(dpy, &major, &minor)) {
			ctx->xfixes_event_base = ev_base;
			if (major >= 2) {
				ctx->xfixes_available = 1;
				XFixesSelectCursorInput(dpy, ctx->root, XFixesDisplayCursorNotifyMask);
			}
			if (major >= 4) {
				ctx->xfixes_can_hide = 1;
				if (hide_remote) {
					XFixesHideCursor(dpy, ctx->root);
					ctx->hidden = 1;
				}
			}
			XFlush(dpy);
		}
	}
	return ctx;
}

static int pulse_cursor_set_hidden(PulseCursorCtx *ctx, int hide) {
	if (!ctx || !ctx->dpy || !ctx->xfixes_can_hide) {
		return 0;
	}
	if (hide && !ctx->hidden) {
		XFixesHideCursor(ctx->dpy, ctx->root);
		XFlush(ctx->dpy);
		ctx->hidden = 1;
	} else if (!hide && ctx->hidden) {
		XFixesShowCursor(ctx->dpy, ctx->root);
		XFlush(ctx->dpy);
		ctx->hidden = 0;
	}
	return 1;
}

static int pulse_cursor_grab(
	PulseCursorCtx *ctx,
	uint16_t *out_hx,
	uint16_t *out_hy,
	uint16_t *out_w,
	uint16_t *out_h,
	uint8_t *out_rgba,
	int max_rgba,
	int *out_unchanged_serial
) {
	if (!ctx || !ctx->dpy || !ctx->xfixes_available) {
		return -1;
	}
	*out_unchanged_serial = 0;

	XFixesCursorImage *img = XFixesGetCursorImage(ctx->dpy);
	if (!img) {
		return -1;
	}
	if (img->width == 0 || img->height == 0 || img->width > 256 || img->height > 256 || !img->pixels) {
		XFree(img);
		return -2;
	}
	if (ctx->last_serial != 0 && img->cursor_serial == ctx->last_serial) {
		XFree(img);
		*out_unchanged_serial = 1;
		return 0;
	}

	int w = (int)img->width;
	int h = (int)img->height;
	int npix = w * h;
	int nbytes = npix * 4;
	if (nbytes > max_rgba) {
		XFree(img);
		return -3;
	}

	int hx = (int)img->xhot;
	int hy = (int)img->yhot;
	if (hx < 0) hx = 0;
	if (hx >= w) hx = w - 1;
	if (hy < 0) hy = 0;
	if (hy >= h) hy = h - 1;

	for (int i = 0; i < npix; i++) {
		uint32_t px = (uint32_t)(img->pixels[i] & 0xFFFFFFFFUL);
		uint8_t a = (uint8_t)(px >> 24);
		uint8_t r = (uint8_t)(px >> 16);
		uint8_t g = (uint8_t)(px >> 8);
		uint8_t b = (uint8_t)(px);
		if (a == 0) {
			r = 0;
			g = 0;
			b = 0;
		} else if (a < 255) {
			int rr = ((int)r * 255 + (int)(a / 2)) / (int)a;
			int gg = ((int)g * 255 + (int)(a / 2)) / (int)a;
			int bb = ((int)b * 255 + (int)(a / 2)) / (int)a;
			r = (uint8_t)(rr > 255 ? 255 : rr);
			g = (uint8_t)(gg > 255 ? 255 : gg);
			b = (uint8_t)(bb > 255 ? 255 : bb);
		}
		int off = i * 4;
		out_rgba[off + 0] = r;
		out_rgba[off + 1] = g;
		out_rgba[off + 2] = b;
		out_rgba[off + 3] = a;
	}

	ctx->last_serial = img->cursor_serial;
	*out_hx = (uint16_t)hx;
	*out_hy = (uint16_t)hy;
	*out_w = (uint16_t)w;
	*out_h = (uint16_t)h;
	XFree(img);
	return nbytes;
}

static void pulse_cursor_close(PulseCursorCtx *ctx) {
	if (!ctx) {
		return;
	}
	if (ctx->dpy) {
		if (ctx->hidden && ctx->xfixes_can_hide) {
			XFixesShowCursor(ctx->dpy, ctx->root);
			XFlush(ctx->dpy);
			ctx->hidden = 0;
		}
		XCloseDisplay(ctx->dpy);
		ctx->dpy = NULL;
	}
	free(ctx);
}
*/
import "C"

import (
	"encoding/binary"
	"errors"
	"flag"
	"sync"
	"unsafe"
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

func (d *CursorDeduplicator) recordSerialDedup() {
	d.mu.Lock()
	d.deduped++
	d.mu.Unlock()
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

// CursorPlane captures X11 cursor shape changes via XFixesGetCursorImage and optionally
// hides the remote cursor with XFixesHideCursor/XFixesShowCursor (safe fallback if XFixes missing).
type CursorPlane struct {
	mu         sync.Mutex
	ctx        *C.PulseCursorCtx
	dedup      *CursorDeduplicator
	rgbaBuf    []byte
	hideRemote bool
}

func NewCursorPlane(display string, hideRemote bool) *CursorPlane {
	p := &CursorPlane{
		dedup:      NewCursorDeduplicator(),
		rgbaBuf:    make([]byte, CursorMaxDim*CursorMaxDim*4),
		hideRemote: hideRemote,
	}
	cDisp := C.CString(display)
	defer C.free(unsafe.Pointer(cDisp))
	hideC := C.int(0)
	if hideRemote {
		hideC = 1
	}
	p.ctx = C.pulse_cursor_open(cDisp, hideC)
	return p
}

func (p *CursorPlane) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ctx != nil && p.ctx.xfixes_available != 0
}

func (p *CursorPlane) HideRemote() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ctx != nil && p.ctx.hidden != 0
}

func (p *CursorPlane) SetHidden(hide bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hideRemote = hide
	if p.ctx == nil {
		return nil
	}
	hideC := C.int(0)
	if hide {
		hideC = 1
	}
	C.pulse_cursor_set_hidden(p.ctx, hideC)
	return nil
}

// Poll fetches the current X11 cursor image and returns a 0x09 packet only if the shape changed.
func (p *CursorPlane) Poll() ([]byte, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx == nil || p.ctx.xfixes_available == 0 {
		return nil, false, nil
	}

	var hx, hy, w, h C.uint16_t
	var unchangedSerial C.int
	n := C.pulse_cursor_grab(
		p.ctx,
		&hx,
		&hy,
		&w,
		&h,
		(*C.uint8_t)(unsafe.Pointer(&p.rgbaBuf[0])),
		C.int(len(p.rgbaBuf)),
		&unchangedSerial,
	)
	if unchangedSerial != 0 {
		p.dedup.recordSerialDedup()
		return nil, false, nil
	}
	if n <= 0 {
		return nil, false, nil
	}
	pkt, _, changed, err := p.dedup.EncodeIfChanged(uint16(hx), uint16(hy), uint16(w), uint16(h), p.rgbaBuf[:int(n)])
	return pkt, changed, err
}

func (p *CursorPlane) LastPacket() []byte {
	return p.dedup.LastPacket()
}

func (p *CursorPlane) DedupStats() CursorDedupStats {
	return p.dedup.Stats()
}

func (p *CursorPlane) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ctx != nil {
		C.pulse_cursor_close(p.ctx)
		p.ctx = nil
	}
	return nil
}
