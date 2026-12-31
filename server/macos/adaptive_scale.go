package main

import (
	"math"
	"sync"
	"time"
)

const (
	AdaptiveScaleDefaultHighMs        = 7.4
	AdaptiveScaleDefaultHysteresisMs  = 0.6
	AdaptiveScaleDefaultSettle        = 180 * time.Millisecond
	AdaptiveScaleDefaultTriggerFrames = 4
	AdaptiveScaleDefaultWindow        = 6
	AdaptiveScaleTargetMaxWidth       = 2560
	AdaptiveScaleTargetMaxHeight      = 1664
	AdaptiveScaleIdleDirtyPct         = 15.0
)

// AdaptiveScaleConfig configures dynamic Retina motion downscaling (e.g. 3024x1964 -> 2560x1664
// when rolling HW encode exceeds 7.4ms, snapping back to full Retina after 180ms of settle).
type AdaptiveScaleConfig struct {
	Enabled        bool
	NativeWidth    int
	NativeHeight   int
	ScaledWidth    int
	ScaledHeight   int
	HighEncodeMs   float64
	SettleDuration time.Duration
	TriggerFrames  int
}

// AdaptiveScaleStats exposes live adaptive motion scale telemetry in /stats.
type AdaptiveScaleStats struct {
	Enabled      bool    `json:"enabled"`
	ScaledDown   bool    `json:"scaled_down"`
	NativeWidth  int     `json:"native_width"`
	NativeHeight int     `json:"native_height"`
	ActiveWidth  int     `json:"active_width"`
	ActiveHeight int     `json:"active_height"`
	Switches     uint64  `json:"switches"`
	ThresholdMs  float64 `json:"threshold_ms"`
	SettleMs     int64   `json:"settle_ms"`
	RollingEncMs float64 `json:"rolling_enc_ms"`
}

// ComputeAdaptiveStepDownDims derives the HiDPI step-down dimensions for a Retina native size.
// For Apple Silicon 14" Retina 3024x1964 this yields exact 2560x1664 (0.8466x linear, 0.717x pixels).
func ComputeAdaptiveStepDownDims(nativeW, nativeH int) (int, int) {
	if nativeW <= AdaptiveScaleTargetMaxWidth && nativeH <= AdaptiveScaleTargetMaxHeight {
		return nativeW, nativeH
	}
	scaleW := float64(AdaptiveScaleTargetMaxWidth) / float64(nativeW)
	scaleH := float64(AdaptiveScaleTargetMaxHeight) / float64(nativeH)
	scale := math.Min(scaleW, scaleH)
	w := roundEven16(int(math.Round(float64(nativeW) * scale)))
	h := roundEven16(int(math.Round(float64(nativeH) * scale)))
	if w < 640 {
		w = 640
	}
	if h < 360 {
		h = 360
	}
	if w > nativeW {
		w = nativeW
	}
	if h > nativeH {
		h = nativeH
	}
	return w, h
}

func roundEven16(v int) int {
	if v <= 16 {
		return 16
	}
	return ((v + 8) / 16) * 16
}

// AdaptiveScaleController tracks rolling hardware encode duration and cleanly steps
// Retina resolution down under sustained heavy motion (> 7.4ms) and snaps right back
// to native Retina after 180ms of settle.
type AdaptiveScaleController struct {
	mu           sync.Mutex
	cfg          AdaptiveScaleConfig
	canScale     bool
	scaledDown   bool
	pixelRatio   float64
	activeW      int
	activeH      int
	window       []float64
	overStreak   int
	lastSwitchAt time.Time
	settleSince  time.Time
	rollingEncMs float64
	switches     uint64
}

func NewAdaptiveScaleController(cfg AdaptiveScaleConfig) *AdaptiveScaleController {
	if cfg.HighEncodeMs <= 0 {
		cfg.HighEncodeMs = AdaptiveScaleDefaultHighMs
	}
	if cfg.SettleDuration <= 0 {
		cfg.SettleDuration = AdaptiveScaleDefaultSettle
	}
	if cfg.TriggerFrames <= 0 {
		cfg.TriggerFrames = AdaptiveScaleDefaultTriggerFrames
	}
	if cfg.ScaledWidth <= 0 || cfg.ScaledHeight <= 0 {
		cfg.ScaledWidth, cfg.ScaledHeight = ComputeAdaptiveStepDownDims(cfg.NativeWidth, cfg.NativeHeight)
	}
	canScale := cfg.Enabled &&
		cfg.NativeWidth > 0 && cfg.NativeHeight > 0 &&
		cfg.ScaledWidth > 0 && cfg.ScaledHeight > 0 &&
		(cfg.ScaledWidth < cfg.NativeWidth || cfg.ScaledHeight < cfg.NativeHeight)

	ratio := 1.0
	if cfg.NativeWidth > 0 && cfg.NativeHeight > 0 {
		ratio = float64(cfg.ScaledWidth*cfg.ScaledHeight) / float64(cfg.NativeWidth*cfg.NativeHeight)
		if ratio <= 0 || ratio > 1.0 {
			ratio = 1.0
		}
	}

	return &AdaptiveScaleController{
		cfg:        cfg,
		canScale:   canScale,
		pixelRatio: ratio,
		activeW:    cfg.NativeWidth,
		activeH:    cfg.NativeHeight,
		window:     make([]float64, 0, AdaptiveScaleDefaultWindow),
	}
}

func (a *AdaptiveScaleController) ActiveDimensions() (int, int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeW, a.activeH, a.scaledDown
}

func (a *AdaptiveScaleController) pushSampleLocked(encodeMs float64) float64 {
	if len(a.window) >= AdaptiveScaleDefaultWindow {
		copy(a.window, a.window[1:])
		a.window[len(a.window)-1] = encodeMs
	} else {
		a.window = append(a.window, encodeMs)
	}
	var sum float64
	for _, v := range a.window {
		sum += v
	}
	a.rollingEncMs = sum / float64(len(a.window))
	return a.rollingEncMs
}

// ObserveEncode records one encoded frame's hardware encode time and returns whether
// the active encode resolution should switch.
func (a *AdaptiveScaleController) ObserveEncode(
	now time.Time,
	encodeMs float64,
	dirtyPct float32,
	hasDirty bool,
) (changed bool, width int, height int, scaledDown bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.canScale {
		return false, a.activeW, a.activeH, false
	}

	avg := a.pushSampleLocked(encodeMs)

	if !a.scaledDown {
		if encodeMs > a.cfg.HighEncodeMs || avg > a.cfg.HighEncodeMs {
			a.overStreak++
		} else {
			a.overStreak = 0
		}
		dwellOK := a.lastSwitchAt.IsZero() || now.Sub(a.lastSwitchAt) >= a.cfg.SettleDuration
		if dwellOK && a.overStreak >= a.cfg.TriggerFrames && avg > a.cfg.HighEncodeMs {
			a.scaledDown = true
			a.activeW = a.cfg.ScaledWidth
			a.activeH = a.cfg.ScaledHeight
			a.lastSwitchAt = now
			a.settleSince = time.Time{}
			a.overStreak = 0
			a.window = a.window[:0]
			a.switches++
			return true, a.activeW, a.activeH, true
		}
		return false, a.activeW, a.activeH, false
	}

	// Currently scaled down (e.g. 2560x1664): project full-Retina encode cost using pixel ratio
	// and check for settle (low dirty area OR projected full-Retina encode cleanly below hysteresis).
	projectedNativeMs := avg / a.pixelRatio
	lowLoadThreshold := a.cfg.HighEncodeMs - AdaptiveScaleDefaultHysteresisMs
	settledFrame := (hasDirty && dirtyPct < AdaptiveScaleIdleDirtyPct) ||
		(len(a.window) >= a.cfg.TriggerFrames && projectedNativeMs < lowLoadThreshold)

	if settledFrame {
		if a.settleSince.IsZero() {
			a.settleSince = now
		} else if now.Sub(a.settleSince) >= a.cfg.SettleDuration {
			a.scaledDown = false
			a.activeW = a.cfg.NativeWidth
			a.activeH = a.cfg.NativeHeight
			a.lastSwitchAt = now
			a.settleSince = time.Time{}
			a.overStreak = 0
			a.window = a.window[:0]
			a.switches++
			return true, a.activeW, a.activeH, false
		}
	} else {
		a.settleSince = time.Time{}
	}

	return false, a.activeW, a.activeH, true
}

// ObserveIdle notifies the controller when the desktop produced no new frame (screen settled).
// After SettleDuration (180ms), a scaled-down session snaps right back to full native Retina.
func (a *AdaptiveScaleController) ObserveIdle(now time.Time) (changed bool, width int, height int, scaledDown bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if !a.canScale || !a.scaledDown {
		return false, a.activeW, a.activeH, a.scaledDown
	}
	if a.settleSince.IsZero() {
		a.settleSince = now
		return false, a.activeW, a.activeH, true
	}
	if now.Sub(a.settleSince) >= a.cfg.SettleDuration {
		a.scaledDown = false
		a.activeW = a.cfg.NativeWidth
		a.activeH = a.cfg.NativeHeight
		a.lastSwitchAt = now
		a.settleSince = time.Time{}
		a.overStreak = 0
		a.window = a.window[:0]
		a.switches++
		return true, a.activeW, a.activeH, false
	}
	return false, a.activeW, a.activeH, true
}

func (a *AdaptiveScaleController) Stats() AdaptiveScaleStats {
	a.mu.Lock()
	defer a.mu.Unlock()
	return AdaptiveScaleStats{
		Enabled:      a.cfg.Enabled,
		ScaledDown:   a.scaledDown,
		NativeWidth:  a.cfg.NativeWidth,
		NativeHeight: a.cfg.NativeHeight,
		ActiveWidth:  a.activeW,
		ActiveHeight: a.activeH,
		Switches:     a.switches,
		ThresholdMs:  a.cfg.HighEncodeMs,
		SettleMs:     a.cfg.SettleDuration.Milliseconds(),
		RollingEncMs: math.Round(a.rollingEncMs*1000) / 1000,
	}
}
