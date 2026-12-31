package gpu

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

func TestWire0x06HeaderByteForByteCompatibility(t *testing.T) {
	payload := []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0xf4, 0x00, 0x33, 0x90, 0x80}
	flags := BuildV8Flags(true, false, true, false)
	if flags != (FlagIsKey | FlagIs444) {
		t.Fatalf("flags = 0x%02x, want 0x%02x", flags, FlagIsKey|FlagIs444)
	}

	hdr := V8FrameHeader{
		Magic:       WireMagicV8,
		Flags:       flags,
		Width:       1920,
		Height:      1080,
		Epoch:       7,
		FrameID:     42,
		ServerPtsUs: 0x0102030405060708,
		GrabConvUs:  915,
		EncUs:       1280,
		CRFQ4:       EncodeCRFQ4(18.5),
	}

	pkt := EncodeV8Frame(hdr, payload)
	if len(pkt) != WireHeaderLenV8+len(payload) {
		t.Fatalf("packet len = %d, want %d", len(pkt), WireHeaderLenV8+len(payload))
	}

	// Exact byte-offset contract matching pulse-v8-gpu/protocol.go.
	if pkt[0] != 0x06 {
		t.Fatalf("offset 0 magic = 0x%02x, want 0x06", pkt[0])
	}
	if pkt[1] != (FlagV8IsKey | FlagV8Is444) {
		t.Fatalf("offset 1 flags = 0x%02x, want 0x%02x", pkt[1], FlagV8IsKey|FlagV8Is444)
	}
	if got := binary.LittleEndian.Uint16(pkt[2:4]); got != 1920 {
		t.Fatalf("offset 2..4 width = %d, want 1920", got)
	}
	if got := binary.LittleEndian.Uint16(pkt[4:6]); got != 1080 {
		t.Fatalf("offset 4..6 height = %d, want 1080", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[6:10]); got != 7 {
		t.Fatalf("offset 6..10 epoch = %d, want 7", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[10:14]); got != 42 {
		t.Fatalf("offset 10..14 fid = %d, want 42", got)
	}
	if got := binary.LittleEndian.Uint64(pkt[14:22]); got != 0x0102030405060708 {
		t.Fatalf("offset 14..22 serverPtsUs = 0x%x, want 0x0102030405060708", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[22:26]); got != 915 {
		t.Fatalf("offset 22..26 grabConvUs = %d, want 915", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[26:30]); got != 1280 {
		t.Fatalf("offset 26..30 encUs = %d, want 1280", got)
	}
	if got := binary.LittleEndian.Uint16(pkt[30:32]); got != 296 {
		t.Fatalf("offset 30..32 crfQ4 = %d, want 296", got)
	}

	dec, outPayload, err := DecodeV8Header(pkt)
	if err != nil {
		t.Fatalf("DecodeV8Header error: %v", err)
	}
	if dec != hdr {
		t.Fatalf("header round-trip mismatch:\ngot:  %+v\nwant: %+v", dec, hdr)
	}
	if !bytes.Equal(outPayload, payload) {
		t.Fatalf("payload mismatch: got %x want %x", outPayload, payload)
	}
	if math.Abs(float64(DecodeCRFQ4(dec.CRFQ4)-18.5)) > 1e-6 {
		t.Fatalf("DecodeCRFQ4 = %v, want 18.5", DecodeCRFQ4(dec.CRFQ4))
	}

	// Verify HEVC + 4:4:4 flag combination.
	hevcFlags := BuildV8Flags(true, true, true, true)
	if hevcFlags != (FlagIsKey | FlagIsPaintover | FlagIs444 | FlagIsHEVC) {
		t.Fatalf("HEVC 444 flags = 0x%02x, want 0x0f", hevcFlags)
	}

	if _, _, err := DecodeV8Header(pkt[:WireHeaderLenV8-1]); err == nil {
		t.Fatalf("expected error on truncated header")
	}
	bad := append([]byte(nil), pkt...)
	bad[0] = 0x05
	if _, _, err := DecodeV8Header(bad); err == nil {
		t.Fatalf("expected error on bad magic byte")
	}
}

func TestCodecInfoForStreamMatchesPulseV8GPU(t *testing.T) {
	cases := []struct {
		codec       FrameCodec
		chroma      ChromaMode
		w, h, fps   int
		wantCodec   string
		wantProfile string
	}{
		{CodecTypeH264, Chroma420, 1280, 720, 60, "avc1.640028", ProfileH264HighHW},
		{CodecTypeH264, Chroma420, 1920, 1080, 60, "avc1.64002A", ProfileH264HighHW},
		{CodecTypeH264, Chroma420, 1920, 1080, 120, "avc1.640033", ProfileH264HighHW},
		{CodecTypeH264, Chroma420, 3840, 2160, 60, "avc1.640034", ProfileH264HighHW},
		{CodecTypeH264, Chroma420, 3840, 2160, 120, "avc1.64003C", ProfileH264HighHW},
		{CodecTypeH264, Chroma444, 1280, 720, 60, "avc1.F40028", ProfileH264High444HW},
		{CodecTypeH264, Chroma444, 1920, 1080, 120, "avc1.F40033", ProfileH264High444HW},
		{CodecTypeH264, Chroma444, 3024, 1964, 60, "avc1.F40034", ProfileH264High444HW},
		{CodecTypeH264, Chroma444, 3024, 1964, 120, "avc1.F4003C", ProfileH264High444HW},
		{CodecTypeHEVC, Chroma420, 1280, 720, 60, "hvc1.1.6.L120.90", ProfileHEVCHW},
		{CodecTypeHEVC, Chroma420, 1920, 1080, 60, "hvc1.1.6.L123.90", ProfileHEVCHW},
		{CodecTypeHEVC, Chroma420, 1920, 1080, 120, "hvc1.1.6.L150.90", ProfileHEVCHW},
		{CodecTypeHEVC, Chroma420, 3840, 2160, 60, "hvc1.1.6.L153.90", ProfileHEVCHW},
		{CodecTypeHEVC, Chroma420, 7680, 4320, 60, "hvc1.1.6.L183.90", ProfileHEVCHW},
		{CodecTypeHEVC, Chroma444, 1280, 720, 60, "hvc1.4.10.L120.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 1920, 1080, 60, "hvc1.4.10.L123.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 3024, 1964, 60, "hvc1.4.10.L153.90", ProfileHEVC444HW},
		{CodecTypeHEVC, Chroma444, 3840, 2160, 120, "hvc1.4.10.L156.90", ProfileHEVC444HW},
	}

	for _, tc := range cases {
		gotCodec, gotProfile := CodecInfoForStream(tc.codec, tc.chroma, tc.w, tc.h, tc.fps)
		if gotCodec != tc.wantCodec || gotProfile != tc.wantProfile {
			t.Fatalf("CodecInfoForStream(%s,%s,%dx%d@%d) = (%q,%q), want (%q,%q)",
				tc.codec, tc.chroma, tc.w, tc.h, tc.fps, gotCodec, gotProfile, tc.wantCodec, tc.wantProfile)
		}
	}
}
