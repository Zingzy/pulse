package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestComputeAdaptiveStepDownDims(t *testing.T) {
	cases := []struct {
		inW, inH     int
		wantW, wantH int
	}{
		{3024, 1964, 2560, 1664},
		{3456, 2234, 2560, 1648},
		{3840, 2160, 2560, 1440},
		{2560, 1664, 2560, 1664},
		{1920, 1080, 1920, 1080},
	}
	for _, tc := range cases {
		w, h := ComputeAdaptiveStepDownDims(tc.inW, tc.inH)
		if w != tc.wantW || h != tc.wantH {
			t.Fatalf("ComputeAdaptiveStepDownDims(%d,%d) = (%d,%d), want (%d,%d)", tc.inW, tc.inH, w, h, tc.wantW, tc.wantH)
		}
	}
}

func TestAdaptiveScaleController_StepDownAndSettleSnapBack(t *testing.T) {
	// Disabled controller must never scale.
	off := NewAdaptiveScaleController(AdaptiveScaleConfig{
		Enabled:      false,
		NativeWidth:  3024,
		NativeHeight: 1964,
	})
	now := time.Now()
	for i := 0; i < 10; i++ {
		changed, w, h, scaled := off.ObserveEncode(now.Add(time.Duration(i)*8*time.Millisecond), 9.5, 80, true)
		if changed || scaled || w != 3024 || h != 1964 {
			t.Fatalf("disabled controller changed unexpectedly: changed=%v scaled=%v %dx%d", changed, scaled, w, h)
		}
	}

	// Enabled Retina 3024x1964 controller: >7.4ms steps down to 2560x1664, 180ms settle snaps back.
	ctl := NewAdaptiveScaleController(AdaptiveScaleConfig{
		Enabled:        true,
		NativeWidth:    3024,
		NativeHeight:   1964,
		HighEncodeMs:   7.4,
		SettleDuration: 180 * time.Millisecond,
	})

	// Under budget (<7.4ms) stays at full Retina 3024x1964.
	cur := now
	for i := 0; i < 8; i++ {
		changed, w, h, scaled := ctl.ObserveEncode(cur, 6.4, 30, true)
		if changed || scaled || w != 3024 || h != 1964 {
			t.Fatalf("under-budget frame %d switched unexpectedly", i)
		}
		cur = cur.Add(8333 * time.Microsecond)
	}

	// Sustained >7.4ms motion triggers step-down to 2560x1664.
	steppedDown := false
	for i := 0; i < 6; i++ {
		changed, w, h, scaled := ctl.ObserveEncode(cur, 8.2, 75, true)
		cur = cur.Add(8333 * time.Microsecond)
		if changed {
			if !scaled || w != 2560 || h != 1664 {
				t.Fatalf("step-down target = %dx%d scaled=%v, want 2560x1664 true", w, h, scaled)
			}
			steppedDown = true
			break
		}
	}
	if !steppedDown {
		t.Fatalf("expected adaptive scale step-down after sustained >7.4ms encodes")
	}

	// While heavy motion continues at 2560x1664 (~5.4ms -> projected 7.53ms full Retina), stay scaled down.
	for i := 0; i < 30; i++ {
		changed, w, h, scaled := ctl.ObserveEncode(cur, 5.4, 70, true)
		cur = cur.Add(8333 * time.Microsecond)
		if changed || !scaled || w != 2560 || h != 1664 {
			t.Fatalf("premature snap-back during sustained motion at iter %d: %dx%d scaled=%v", i, w, h, scaled)
		}
	}

	// 120ms of low-dirty settle (< 180ms) must NOT snap back yet.
	for i := 0; i < 12; i++ {
		changed, _, _, scaled := ctl.ObserveEncode(cur, 4.1, 4.0, true)
		cur = cur.Add(10 * time.Millisecond)
		if changed || !scaled {
			t.Fatalf("snapped back before 180ms settle elapsed (at %dms)", i*10)
		}
	}

	// Advancing past 180ms of settle snaps right back to full 3024x1964 Retina!
	snappedBack := false
	for i := 0; i < 12; i++ {
		changed, w, h, scaled := ctl.ObserveEncode(cur, 4.0, 2.0, true)
		cur = cur.Add(10 * time.Millisecond)
		if changed {
			if scaled || w != 3024 || h != 1964 {
				t.Fatalf("snap-back target = %dx%d scaled=%v, want 3024x1964 false", w, h, scaled)
			}
			snappedBack = true
			break
		}
	}
	if !snappedBack {
		t.Fatalf("expected snap-back to 3024x1964 after 180ms settle")
	}

	st := ctl.Stats()
	if st.Switches != 2 || st.ScaledDown || st.ActiveWidth != 3024 || st.ActiveHeight != 1964 {
		t.Fatalf("unexpected final AdaptiveScaleStats: %+v", st)
	}

	// Also verify ObserveIdle snaps back cleanly after 180ms when screen freezes.
	cur = cur.Add(200 * time.Millisecond)
	for i := 0; i < 6; i++ {
		ctl.ObserveEncode(cur, 8.6, 80, true)
		cur = cur.Add(8 * time.Millisecond)
	}
	if _, _, scaled := ctl.ActiveDimensions(); !scaled {
		t.Fatalf("expected second step-down")
	}
	changed, _, _, _ := ctl.ObserveIdle(cur)
	if changed {
		t.Fatalf("first idle observation should start timer, not snap immediately")
	}
	changed, w, h, scaled := ctl.ObserveIdle(cur.Add(185 * time.Millisecond))
	if !changed || scaled || w != 3024 || h != 1964 {
		t.Fatalf("ObserveIdle after 185ms = changed=%v scaled=%v %dx%d, want true false 3024x1964", changed, scaled, w, h)
	}
}

type mockResizableCapturer struct {
	mu      sync.Mutex
	w, h    int
	dirty   float32
	stopped atomic.Bool
}

func (m *mockResizableCapturer) Start() error { return nil }
func (m *mockResizableCapturer) Stop() error  { m.stopped.Store(true); return nil }
func (m *mockResizableCapturer) Dimensions() (int, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.w, m.h
}
func (m *mockResizableCapturer) SetTargetSize(w, h int) error {
	m.mu.Lock()
	m.w, m.h = w, h
	m.mu.Unlock()
	return nil
}
func (m *mockResizableCapturer) Backend() string { return "mock-resizable" }
func (m *mockResizableCapturer) WaitFrame(_ int) (*CapturedFrame, error) {
	if m.stopped.Load() {
		return nil, ErrEncoderClosed
	}
	m.mu.Lock()
	w, h, d := m.w, m.h, m.dirty
	m.mu.Unlock()
	return &CapturedFrame{Width: w, Height: h, GrabUs: 50, DirtyPct: d, DirtyRects: 2, HasDirty: true}, nil
}

type mockAdaptiveEncoder struct {
	w, h   int
	encUs  *atomic.Uint32
}

func (e *mockAdaptiveEncoder) Encode(f *CapturedFrame, forceIDR bool) (*EncodedFrame, error) {
	us := e.encUs.Load()
	if e.w == 2560 {
		us = us * 60 / 100
	}
	data := []byte{0x00, 0x00, 0x00, 0x01, 0x41, 0x9a}
	if forceIDR {
		data = []byte{0x00, 0x00, 0x00, 0x01, 0x67, 0x64, 0x00, 0x3c, 0x00, 0x00, 0x00, 0x01, 0x65, 0x88}
	}
	return &EncodedFrame{Data: data, IsKeyframe: forceIDR, Is444: true, EncodeUs: us, EffectiveCRF: 18, BitrateKbps: 28000, PtsUs: f.PtsUs}, nil
}
func (e *mockAdaptiveEncoder) UpdateRate(_ int, _ float32) error { return nil }
func (e *mockAdaptiveEncoder) CodecInfo() (string, string) {
	return CodecInfoForStream(CodecTypeHEVC, Chroma444, e.w, e.h, 120)
}
func (e *mockAdaptiveEncoder) Backend() string   { return "mock-vt-hw" }
func (e *mockAdaptiveEncoder) UsingHardware() bool { return true }
func (e *mockAdaptiveEncoder) Close() error      { return nil }

type recordingSink struct {
	id      uint64
	mu      sync.Mutex
	widths  []uint16
	heights []uint16
	keys    []bool
	binaries [][]byte
}

func (s *recordingSink) ClientID() uint64 { return s.id }
func (s *recordingSink) SendFrame(pkt []byte, _ uint32, isKey bool) bool {
	hdr, _, err := DecodeV8Header(pkt)
	if err != nil {
		return false
	}
	s.mu.Lock()
	s.widths = append(s.widths, hdr.Width)
	s.heights = append(s.heights, hdr.Height)
	s.keys = append(s.keys, isKey)
	s.mu.Unlock()
	return true
}
func (s *recordingSink) SendText(_ string) {}
func (s *recordingSink) SendBinary(pkt []byte) {
	cp := append([]byte(nil), pkt...)
	s.mu.Lock()
	s.binaries = append(s.binaries, cp)
	s.mu.Unlock()
}

func TestBroadcaster_AdaptiveScaleEndToEnd(t *testing.T) {
	var encUs atomic.Uint32
	encUs.Store(8600) // > 7.4ms -> triggers step-down to 2560x1664!

	capMock := &mockResizableCapturer{w: 3024, h: 1964, dirty: 65}
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:                    3024,
		Height:                   1964,
		FPS:                      120,
		Codec:                    CodecTypeHEVC,
		Chroma:                   Chroma444,
		AdaptiveScale:            true,
		AdaptiveScaleThresholdMs: 7.4,
		AdaptiveScaleSettle:      60 * time.Millisecond,
		CapturerFactory: func(_, _, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return capMock, nil
		},
		EncoderFactory: func(cfg EncoderConfig) (FrameEncoder, error) {
			return &mockAdaptiveEncoder{w: cfg.Width, h: cfg.Height, encUs: &encUs}, nil
		},
	})
	defer b.Close()

	sink := &recordingSink{id: b.NextClientID()}
	b.AddClient(sink)
	defer b.RemoveClient(sink)

	// Wait for step-down to 2560x1664.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := b.Stats()
		if st.AdaptiveScale != nil && st.AdaptiveScale.ScaledDown && st.Width == 2560 && st.Height == 1664 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := b.Stats()
	if st.AdaptiveScale == nil || !st.AdaptiveScale.ScaledDown || st.Width != 2560 || st.Height != 1664 {
		t.Fatalf("expected step-down to 2560x1664, got stats=%+v", st.AdaptiveScale)
	}

	// Settle motion & reduce encode cost -> expect snap-back to 3024x1964!
	capMock.mu.Lock()
	capMock.dirty = 5
	capMock.mu.Unlock()
	encUs.Store(5200)

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st = b.Stats()
		if st.AdaptiveScale != nil && !st.AdaptiveScale.ScaledDown && st.AdaptiveScale.Switches >= 2 && st.Width == 3024 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st.AdaptiveScale == nil || st.AdaptiveScale.ScaledDown || st.AdaptiveScale.Switches < 2 || st.Width != 3024 || st.Height != 1964 {
		t.Fatalf("expected snap-back to 3024x1964, got stats=%+v", st.AdaptiveScale)
	}

	// Verify the first frame at 2560x1664 and first frame back at 3024x1964 were IDR keyframes.
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sawDownKey := false
	sawUpKey := false
	for i := 1; i < len(sink.widths); i++ {
		if sink.widths[i] == 2560 && sink.widths[i-1] == 3024 && sink.keys[i] {
			sawDownKey = true
		}
		if sink.widths[i] == 3024 && sink.widths[i-1] == 2560 && sink.keys[i] {
			sawUpKey = true
		}
	}
	if !sawDownKey || !sawUpKey {
		t.Fatalf("expected IDR keyframes on both scale transitions (sawDownKey=%v sawUpKey=%v totalFrames=%d)", sawDownKey, sawUpKey, len(sink.widths))
	}
}
