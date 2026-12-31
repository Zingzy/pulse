package main

import (
	"testing"
)

func TestDynamicOpusEncoderCompressesPCM16(t *testing.T) {
	enc, err := TryOpenDynamicOpusEncoder(AudioDefaultSampleRate, AudioDefaultChannels, OpusDefaultBitrateBps)
	if err != nil {
		t.Skipf("libopus not installed on host: %v", err)
	}
	defer func() { _ = enc.Close() }()

	pcm := GeneratePCM16SineFrame(440.0, 12000, AudioDefaultSampleRate, AudioDefaultChannels, AudioDefaultFrameMs, 0)
	if len(pcm) != AudioDefaultPCM16FrameBytes {
		t.Fatalf("unexpected PCM length %d", len(pcm))
	}

	codec, opusPkt, encErr := enc.Encode(pcm)
	if encErr != nil {
		t.Fatalf("Encode failed: %v", encErr)
	}
	if codec != AudioCodecOpus {
		t.Fatalf("expected AudioCodecOpus (%d), got %d", AudioCodecOpus, codec)
	}
	if len(opusPkt) < 4 || len(opusPkt) > 400 {
		t.Fatalf("expected compressed Opus frame in [4..400] bytes (vs %d PCM), got %d", len(pcm), len(opusPkt))
	}
	ratio := float64(len(pcm)) / float64(len(opusPkt))
	t.Logf("Opus 48kHz stereo 20ms: %d B PCM -> %d B Opus (%.1fx compression)", len(pcm), len(opusPkt), ratio)
}

func TestScrollAckMessageIncludesChangedRectAndMoved(t *testing.T) {
	b := NewV8Broadcaster(":99", "pulse-fast", 1280, 720, 60, 18.0, 8000)
	b.SetLastChangedRect(0, 148, 1280, 572, true)
	r, ok := b.lastScrollRectSnapshot()
	if !ok || r != [4]int{0, 148, 1280, 572} {
		t.Fatalf("unexpected changed rect snapshot: ok=%v rect=%v", ok, r)
	}
	b.SetLastChangedRect(0, 0, 0, 0, true)
	r2, ok2 := b.lastScrollRectSnapshot()
	if !ok2 || r2[2] != 0 || r2[3] != 0 {
		t.Fatalf("expected empty moved=false rect, got ok=%v rect=%v", ok2, r2)
	}
}
