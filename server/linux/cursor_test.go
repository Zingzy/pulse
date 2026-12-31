package main

import (
	"bytes"
	"encoding/binary"
	"hash/fnv"
	"sync"
	"testing"
)

func makeCursorRGBA(w, h int, seed byte) []byte {
	out := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		off := i * 4
		out[off+0] = byte((i*13 + int(seed)*31) & 0xff)
		out[off+1] = byte((i*7 + int(seed)*17) & 0xff)
		out[off+2] = byte((i*29 + int(seed)*53) & 0xff)
		out[off+3] = 255
	}
	return out
}

func TestCursorWire09EncodeDecodeAndExactByteLayout(t *testing.T) {
	rgba := makeCursorRGBA(16, 20, 1)
	wantHash := HashCursorRGBA(rgba)

	// Verify HashCursorRGBA matches standard library FNV-1a 32-bit bit-for-bit.
	std := fnv.New32a()
	_, _ = std.Write(rgba)
	if wantHash != std.Sum32() {
		t.Fatalf("HashCursorRGBA = 0x%08x, want std fnv32a 0x%08x", wantHash, std.Sum32())
	}

	pkt, err := EncodeCursorFrame(CursorFrame{
		HotX: 3,
		HotY: 5,
		W:    16,
		H:    20,
		RGBA: rgba,
	})
	if err != nil {
		t.Fatalf("EncodeCursorFrame error: %v", err)
	}
	if len(pkt) != CursorWireHeaderLen+len(rgba) {
		t.Fatalf("packet len = %d, want %d", len(pkt), CursorWireHeaderLen+len(rgba))
	}

	// Exact byte-for-byte wire layout check: [0x09][hotX:u16][hotY:u16][w:u16][h:u16][hash:u32][rgba...]
	if pkt[0] != 0x09 {
		t.Fatalf("byte[0] magic = 0x%02x, want 0x09", pkt[0])
	}
	if got := binary.LittleEndian.Uint16(pkt[1:3]); got != 3 {
		t.Fatalf("offset 1..3 hotX = %d, want 3", got)
	}
	if got := binary.LittleEndian.Uint16(pkt[3:5]); got != 5 {
		t.Fatalf("offset 3..5 hotY = %d, want 5", got)
	}
	if got := binary.LittleEndian.Uint16(pkt[5:7]); got != 16 {
		t.Fatalf("offset 5..7 w = %d, want 16", got)
	}
	if got := binary.LittleEndian.Uint16(pkt[7:9]); got != 20 {
		t.Fatalf("offset 7..9 h = %d, want 20", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[9:13]); got != wantHash {
		t.Fatalf("offset 9..13 hash = 0x%08x, want 0x%08x", got, wantHash)
	}
	if !bytes.Equal(pkt[13:], rgba) {
		t.Fatalf("offset 13.. RGBA payload mismatch")
	}

	dec, err := DecodeCursorFrame(pkt)
	if err != nil {
		t.Fatalf("DecodeCursorFrame error: %v", err)
	}
	if dec.HotX != 3 || dec.HotY != 5 || dec.W != 16 || dec.H != 20 || dec.Hash != wantHash {
		t.Fatalf("decoded header mismatch: %+v", dec)
	}
	if !bytes.Equal(dec.RGBA, rgba) {
		t.Fatalf("decoded RGBA mismatch")
	}
}

func TestCursorDeduplicatorShapeTransitions(t *testing.T) {
	dedup := NewCursorDeduplicator()
	arrow := makeCursorRGBA(24, 24, 1)
	ibeam := makeCursorRGBA(24, 24, 2)
	hand := makeCursorRGBA(24, 24, 3)

	// Initial arrow emits.
	pkt1, hArrow, changed, err := dedup.EncodeIfChanged(1, 1, 24, 24, arrow)
	if err != nil || !changed || len(pkt1) == 0 {
		t.Fatalf("initial arrow failed: changed=%v len=%d err=%v", changed, len(pkt1), err)
	}

	// Repeated identical arrow frames are deduplicated.
	for i := 0; i < 5; i++ {
		pkt, h, ch, err := dedup.EncodeIfChanged(1, 1, 24, 24, arrow)
		if err != nil || ch || pkt != nil || h != hArrow {
			t.Fatalf("dup arrow #%d: changed=%v pktLen=%d hash=0x%x err=%v", i, ch, len(pkt), h, err)
		}
	}

	// Hotspot-only change on same RGBA still transmits.
	pktHot, _, changed, err := dedup.EncodeIfChanged(2, 1, 24, 24, arrow)
	if err != nil || !changed || len(pktHot) == 0 {
		t.Fatalf("hotspot change should transmit: changed=%v err=%v", changed, err)
	}

	// Transition arrow -> I-beam -> hand -> I-beam transmits each change and deduplicates repeats.
	pkt2, hIbeam, changed, err := dedup.EncodeIfChanged(12, 12, 24, 24, ibeam)
	if err != nil || !changed || len(pkt2) == 0 || hIbeam == hArrow {
		t.Fatalf("ibeam transition failed: changed=%v err=%v", changed, err)
	}
	if _, _, ch, err := dedup.EncodeIfChanged(12, 12, 24, 24, ibeam); err != nil || ch {
		t.Fatalf("dup ibeam should dedup: ch=%v err=%v", ch, err)
	}

	pkt3, hHand, changed, err := dedup.EncodeIfChanged(6, 0, 24, 24, hand)
	if err != nil || !changed || len(pkt3) == 0 || hHand == hIbeam {
		t.Fatalf("hand transition failed: changed=%v err=%v", changed, err)
	}

	stats := dedup.Stats()
	if stats.Sent != 4 || stats.Deduped != 6 || stats.LastHash != hHand {
		t.Fatalf("unexpected dedup stats: %+v (want sent=4 deduped=6 lastHash=0x%x)", stats, hHand)
	}

	last := dedup.LastPacket()
	if !bytes.Equal(last, pkt3) {
		t.Fatalf("LastPacket mismatch")
	}

	// Concurrent safety check under -race.
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			buf := arrow
			if id%2 == 1 {
				buf = ibeam
			}
			for i := 0; i < 20; i++ {
				_, _, _, _ = dedup.EncodeIfChanged(1, 1, 24, 24, buf)
				_ = dedup.LastPacket()
				_ = dedup.Stats()
			}
		}(g)
	}
	wg.Wait()

	dedup.Reset()
	if dedup.LastPacket() != nil {
		t.Fatalf("expected nil LastPacket after Reset")
	}
}

func TestCursorBoundsAndValidation(t *testing.T) {
	validRGBA := makeCursorRGBA(8, 8, 9)

	badEncodes := []struct {
		name string
		f    CursorFrame
	}{
		{"zero_width", CursorFrame{W: 0, H: 8, RGBA: nil}},
		{"zero_height", CursorFrame{W: 8, H: 0, RGBA: nil}},
		{"too_wide", CursorFrame{W: CursorMaxDim + 1, H: 8, RGBA: make([]byte, (CursorMaxDim+1)*8*4)}},
		{"too_tall", CursorFrame{W: 8, H: CursorMaxDim + 1, RGBA: make([]byte, 8*(CursorMaxDim+1)*4)}},
		{"hotx_oob", CursorFrame{HotX: 8, HotY: 0, W: 8, H: 8, RGBA: validRGBA}},
		{"hoty_oob", CursorFrame{HotX: 0, HotY: 8, W: 8, H: 8, RGBA: validRGBA}},
		{"short_rgba", CursorFrame{W: 8, H: 8, RGBA: validRGBA[:len(validRGBA)-1]}},
		{"long_rgba", CursorFrame{W: 8, H: 8, RGBA: append(append([]byte(nil), validRGBA...), 0)}},
	}
	for _, tc := range badEncodes {
		t.Run("encode_"+tc.name, func(t *testing.T) {
			if _, err := EncodeCursorFrame(tc.f); err == nil {
				t.Fatalf("expected EncodeCursorFrame error for %s", tc.name)
			}
		})
	}

	goodPkt, err := EncodeCursorFrame(CursorFrame{HotX: 1, HotY: 2, W: 8, H: 8, RGBA: validRGBA})
	if err != nil {
		t.Fatalf("good EncodeCursorFrame failed: %v", err)
	}

	// Truncated header
	if _, err := DecodeCursorFrame(goodPkt[:CursorWireHeaderLen-1]); err == nil {
		t.Fatalf("expected error on truncated header")
	}
	// Wrong magic
	badMagic := append([]byte(nil), goodPkt...)
	badMagic[0] = 0x06
	if _, err := DecodeCursorFrame(badMagic); err == nil {
		t.Fatalf("expected error on wrong magic")
	}
	// Truncated RGBA payload
	if _, err := DecodeCursorFrame(goodPkt[:len(goodPkt)-4]); err == nil {
		t.Fatalf("expected error on truncated payload")
	}
	// Trailing bytes
	if _, err := DecodeCursorFrame(append(append([]byte(nil), goodPkt...), 0xff)); err == nil {
		t.Fatalf("expected error on trailing garbage bytes")
	}
	// Max valid dimensions (256x256)
	maxRGBA := make([]byte, CursorMaxDim*CursorMaxDim*4)
	maxPkt, err := EncodeCursorFrame(CursorFrame{HotX: 255, HotY: 255, W: CursorMaxDim, H: CursorMaxDim, RGBA: maxRGBA})
	if err != nil {
		t.Fatalf("max 256x256 cursor should encode cleanly: %v", err)
	}
	if _, err := DecodeCursorFrame(maxPkt); err != nil {
		t.Fatalf("max 256x256 cursor should decode cleanly: %v", err)
	}
}

func TestUnpremultiplyARGBToRGBAAndPlaneStubSafety(t *testing.T) {
	argb := []uint32{
		0x00112233, // alpha=0 -> transparent black
		0xFF102030, // alpha=255 -> exact straight RGB
		0x80402080, // alpha=128 -> unpremultiplied (~128, ~64, 255)
	}
	rgba := UnpremultiplyARGBToRGBA(argb, nil)
	if len(rgba) != 12 {
		t.Fatalf("rgba len = %d, want 12", len(rgba))
	}
	if rgba[0] != 0 || rgba[1] != 0 || rgba[2] != 0 || rgba[3] != 0 {
		t.Fatalf("pixel 0 mismatch: %v", rgba[0:4])
	}
	if rgba[4] != 0x10 || rgba[5] != 0x20 || rgba[6] != 0x30 || rgba[7] != 0xFF {
		t.Fatalf("pixel 1 mismatch: %v", rgba[4:8])
	}
	if rgba[8] < 126 || rgba[8] > 129 || rgba[9] < 62 || rgba[9] > 65 || rgba[10] != 255 || rgba[11] != 0x80 {
		t.Fatalf("pixel 2 unpremultiply mismatch: %v", rgba[8:12])
	}

	// CursorPlane must open/poll/toggle/close safely even without X11 or XFixes.
	plane := NewCursorPlane(":999", HideRemoteCursorFlag())
	if err := plane.SetHidden(true); err != nil {
		t.Fatalf("SetHidden(true) error: %v", err)
	}
	if err := plane.SetHidden(false); err != nil {
		t.Fatalf("SetHidden(false) error: %v", err)
	}
	if _, _, err := plane.Poll(); err != nil {
		t.Fatalf("Poll() error: %v", err)
	}
	if err := plane.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
}
