package main

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// PacerDefaultFPS is the default capture cadence used to bound pacing spread.
	PacerDefaultFPS = 60

	// PacerDefaultTargetSpread is the nominal pacing window for multi-packet bursts at 60 fps.
	PacerDefaultTargetSpread = 4500 * time.Microsecond

	// PacerDefaultMinSpread is the floor pacing duration for medium multi-packet bursts.
	PacerDefaultMinSpread = 1 * time.Millisecond

	// PacerDefaultMaxSpread is the upper target ceiling before the frame-interval cap.
	PacerDefaultMaxSpread = 12 * time.Millisecond

	// PacerDefaultFrameFraction caps every burst spread to <= 45% of one frame interval.
	PacerDefaultFrameFraction = 0.45

	// PacerDefaultImmediateThreshold lets 1-2 packet tiny frames transmit with 0 ms pacing delay.
	PacerDefaultImmediateThreshold = 2

	// PacerDefaultInitialBitrateBps is the initial BBR pacing rate (25 Mbps).
	PacerDefaultInitialBitrateBps int64 = 25_000_000

	// PacerDefaultMinBitrateBps is the congestion-backoff bitrate floor (2 Mbps).
	PacerDefaultMinBitrateBps int64 = 2_000_000

	// PacerDefaultMaxBitrateBps is the probe bitrate ceiling (80 Mbps).
	PacerDefaultMaxBitrateBps int64 = 80_000_000

	pacerMinPerPacketGap = 250 * time.Microsecond
)

// ErrPacerPreempted is returned when a newer keyframe or evicted frame cancels an in-flight paced burst.
var ErrPacerPreempted = errors.New("v8-pacer: burst preempted by newer frame")

// PacerConfig tunes the BBR-style microsecond packet pacer.
type PacerConfig struct {
	FPS                     int
	TargetSpread            time.Duration
	MinSpread               time.Duration
	MaxSpread               time.Duration
	FrameIntervalFraction   float64
	ImmediateBurstThreshold int
	InitialBitrateBps       int64
	MinBitrateBps           int64
	MaxBitrateBps           int64
}

// PacerStats reports live telemetry for PacketPacer.
type PacerStats struct {
	PacedPackets      uint64  `json:"paced_packets"`
	ImmediatePackets  uint64  `json:"immediate_packets"`
	SpreadBursts      uint64  `json:"spread_bursts"`
	AvgSpreadUs       float64 `json:"avg_spread_us"`
	BurstDropsAvoided uint64  `json:"burst_drops_avoided"`
	PreemptedBursts   uint64  `json:"preempted_bursts"`
	TargetBitrateBps  int64   `json:"target_bitrate_bps"`
	TargetSpreadUs    int64   `json:"target_spread_us"`
	LossRate          float64 `json:"loss_rate"`
}

// PacketPacer spreads multi-packet MTU bursts evenly across min(targetSpread, frameInterval*0.45)
// to prevent Wi-Fi bufferbloat and NIC tail drops, while transmitting 1-2 packet tiny deltas
// immediately with 0 ms delay. The hot pacing path performs zero heap allocations and is
// immediately preemptible when a newer keyframe or evicted frame supersedes the current burst.
type PacketPacer struct {
	cfgMu              sync.Mutex
	fps                int
	frameInterval      time.Duration
	frameFraction      float64
	baseTargetSpread   time.Duration
	curTargetSpread    time.Duration
	minSpread          time.Duration
	maxSpread          time.Duration
	immediateThreshold int
	targetBitrateBps   int64
	minBitrateBps      int64
	maxBitrateBps      int64
	lossRate           float64

	sendMu    sync.Mutex
	timer     *time.Timer
	preemptCh chan struct{}
	gen       atomic.Uint64

	pacedPackets      atomic.Uint64
	immediatePackets  atomic.Uint64
	spreadBursts      atomic.Uint64
	totalSpreadUs     atomic.Uint64
	burstDropsAvoided atomic.Uint64
	preemptedBursts   atomic.Uint64
	bitrateSnap       atomic.Int64
	targetSpreadUs    atomic.Int64
	lossRateBits      atomic.Uint64
}

// NewPacketPacer creates a BBR-style microsecond packet pacer with zero-alloc timer reuse.
func NewPacketPacer(cfg PacerConfig) *PacketPacer {
	fps := cfg.FPS
	if fps <= 0 {
		fps = PacerDefaultFPS
	}
	targetSpread := cfg.TargetSpread
	if targetSpread <= 0 {
		targetSpread = PacerDefaultTargetSpread
	}
	minSpread := cfg.MinSpread
	if minSpread <= 0 {
		minSpread = PacerDefaultMinSpread
	}
	maxSpread := cfg.MaxSpread
	if maxSpread <= 0 {
		maxSpread = PacerDefaultMaxSpread
	}
	if maxSpread < targetSpread {
		maxSpread = targetSpread
	}
	frac := cfg.FrameIntervalFraction
	if frac <= 0 || frac > 0.9 {
		frac = PacerDefaultFrameFraction
	}
	imm := cfg.ImmediateBurstThreshold
	if imm <= 0 {
		imm = PacerDefaultImmediateThreshold
	}
	minBps := cfg.MinBitrateBps
	if minBps <= 0 {
		minBps = PacerDefaultMinBitrateBps
	}
	maxBps := cfg.MaxBitrateBps
	if maxBps <= 0 {
		maxBps = PacerDefaultMaxBitrateBps
	}
	if maxBps < minBps {
		maxBps = minBps
	}
	initBps := cfg.InitialBitrateBps
	if initBps <= 0 {
		initBps = PacerDefaultInitialBitrateBps
	}
	if initBps < minBps {
		initBps = minBps
	}
	if initBps > maxBps {
		initBps = maxBps
	}

	frameInterval := time.Second / time.Duration(fps)
	t := time.NewTimer(time.Hour)
	t.Stop()

	p := &PacketPacer{
		fps:                fps,
		frameInterval:      frameInterval,
		frameFraction:      frac,
		baseTargetSpread:   targetSpread,
		curTargetSpread:    targetSpread,
		minSpread:          minSpread,
		maxSpread:          maxSpread,
		immediateThreshold: imm,
		targetBitrateBps:   initBps,
		minBitrateBps:      minBps,
		maxBitrateBps:      maxBps,
		timer:              t,
		preemptCh:          make(chan struct{}, 1),
	}
	p.bitrateSnap.Store(initBps)
	p.targetSpreadUs.Store(p.effectiveCapLocked().Microseconds())
	p.lossRateBits.Store(math.Float64bits(0))
	return p
}

// Close releases the reusable pacing timer.
func (p *PacketPacer) Close() {
	if p == nil {
		return
	}
	p.Preempt()
	p.sendMu.Lock()
	if p.timer != nil {
		p.timer.Stop()
	}
	p.sendMu.Unlock()
}

// Generation returns the current preemption generation counter.
func (p *PacketPacer) Generation() uint64 {
	return p.gen.Load()
}

// Preempt immediately cancels any in-flight paced burst so a newer keyframe or evicted frame
// can begin transmitting with zero tail delay.
func (p *PacketPacer) Preempt() uint64 {
	next := p.gen.Add(1)
	select {
	case p.preemptCh <- struct{}{}:
	default:
	}
	return next
}

// SetFPS updates the capture frame interval used to cap pacing spread.
func (p *PacketPacer) SetFPS(fps int) {
	if fps <= 0 {
		return
	}
	p.cfgMu.Lock()
	p.fps = fps
	p.frameInterval = time.Second / time.Duration(fps)
	p.targetSpreadUs.Store(p.effectiveCapLocked().Microseconds())
	p.cfgMu.Unlock()
}

// OnLossFeedback applies BBR-style congestion backoff on packet loss and gradual probe ramp-up
// when the link is clean, dynamically adapting both target bitrate and burst pacing spread.
func (p *PacketPacer) OnLossFeedback(lossRate float64, rttMs float64, recvBitrateBps int64) {
	if math.IsNaN(lossRate) || lossRate < 0 {
		lossRate = 0
	}
	if lossRate > 1.0 {
		lossRate = 1.0
	}

	p.cfgMu.Lock()
	defer p.cfgMu.Unlock()

	if lossRate > p.lossRate {
		p.lossRate = 0.3*p.lossRate + 0.7*lossRate
	} else {
		p.lossRate = 0.8*p.lossRate + 0.2*lossRate
	}

	maxFrameSpread := p.maxFrameSpreadLocked()
	upperSpread := min(p.maxSpread, maxFrameSpread)
	if upperSpread < p.baseTargetSpread {
		upperSpread = maxFrameSpread
	}

	switch {
	case lossRate > 0.02:
		backoff := math.Max(0.55, 1.0-lossRate*1.5)
		nextBps := int64(float64(p.targetBitrateBps) * backoff)
		if recvBitrateBps > 0 && recvBitrateBps < nextBps {
			nextBps = (nextBps + recvBitrateBps) / 2
		}
		if nextBps < p.minBitrateBps {
			nextBps = p.minBitrateBps
		}
		p.targetBitrateBps = nextBps

		extra := upperSpread - p.baseTargetSpread
		if extra > 0 {
			severity := math.Min(1.0, lossRate*4.0)
			widened := p.baseTargetSpread + time.Duration(float64(extra)*severity)
			if widened > p.curTargetSpread {
				p.curTargetSpread = widened
			}
		}

	case lossRate <= 0.01:
		nextBps := int64(float64(p.targetBitrateBps)*1.10) + 250_000
		if recvBitrateBps > 0 && nextBps > recvBitrateBps*2 {
			nextBps = max(p.targetBitrateBps, recvBitrateBps*2)
		}
		if nextBps > p.maxBitrateBps {
			nextBps = p.maxBitrateBps
		}
		p.targetBitrateBps = nextBps

		if p.curTargetSpread > p.baseTargetSpread {
			p.curTargetSpread = p.baseTargetSpread + (p.curTargetSpread-p.baseTargetSpread)/2
		}
	}

	if rttMs > 80.0 && upperSpread > p.curTargetSpread {
		bump := time.Duration(math.Min(1500.0, (rttMs-80.0)*10.0)) * time.Microsecond
		p.curTargetSpread = min(upperSpread, p.curTargetSpread+bump)
	}

	p.bitrateSnap.Store(p.targetBitrateBps)
	p.targetSpreadUs.Store(p.effectiveCapLocked().Microseconds())
	p.lossRateBits.Store(math.Float64bits(p.lossRate))
}

func (p *PacketPacer) maxFrameSpreadLocked() time.Duration {
	return time.Duration(float64(p.frameInterval) * p.frameFraction)
}

func (p *PacketPacer) effectiveCapLocked() time.Duration {
	capSpread := p.maxFrameSpreadLocked()
	if p.curTargetSpread < capSpread {
		capSpread = p.curTargetSpread
	}
	if capSpread < 0 {
		return 0
	}
	return capSpread
}

// ComputeSpread computes the total pacing duration for a burst of packetCount packets totaling
// totalBytes. Tiny bursts (<= ImmediateBurstThreshold, default 2) return 0 for immediate send.
// Larger bursts are paced across min(targetSpread, frameInterval * 0.45) using current BBR rate.
func (p *PacketPacer) ComputeSpread(packetCount int, totalBytes int) time.Duration {
	p.cfgMu.Lock()
	imm := p.immediateThreshold
	capSpread := p.effectiveCapLocked()
	minSpread := p.minSpread
	bps := p.targetBitrateBps
	p.cfgMu.Unlock()

	if packetCount <= imm || capSpread <= 0 {
		return 0
	}

	var wireSpread time.Duration
	if totalBytes > 0 && bps > 0 {
		sec := (float64(totalBytes) * 8.0) / float64(bps)
		wireSpread = time.Duration(sec * float64(time.Second))
	}

	minGapSpread := pacerMinPerPacketGap * time.Duration(packetCount-1)
	spread := wireSpread
	if spread < minGapSpread {
		spread = minGapSpread
	}
	if packetCount >= 6 && spread < minSpread {
		spread = minSpread
	}
	if spread > capSpread {
		spread = capSpread
	}
	return spread
}

// PaceBurst transmits packets using the current generation. It performs zero heap allocations on
// the hot path and stops immediately if Preempt() is called or ctx is canceled.
func (p *PacketPacer) PaceBurst(
	ctx context.Context,
	packets [][]byte,
	send func([]byte) error,
) (int, error) {
	return p.PaceBurstWithGen(ctx, p.gen.Load(), packets, send)
}

// PaceBurstWithGen transmits packets only while the pacer generation matches expectedGen.
func (p *PacketPacer) PaceBurstWithGen(
	ctx context.Context,
	expectedGen uint64,
	packets [][]byte,
	send func([]byte) error,
) (int, error) {
	n := len(packets)
	if n == 0 || send == nil {
		return 0, nil
	}

	p.sendMu.Lock()
	defer p.sendMu.Unlock()

	select {
	case <-p.preemptCh:
	default:
	}

	if p.gen.Load() != expectedGen {
		p.preemptedBursts.Add(1)
		return 0, ErrPacerPreempted
	}

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}

	totalBytes := 0
	for i := 0; i < n; i++ {
		totalBytes += len(packets[i])
	}

	spread := p.ComputeSpread(n, totalBytes)
	imm := p.immediateThreshold

	if spread <= 0 {
		sent := 0
		for i := 0; i < n; i++ {
			if p.gen.Load() != expectedGen {
				p.preemptedBursts.Add(1)
				return sent, ErrPacerPreempted
			}
			if ctx != nil && ctx.Err() != nil {
				return sent, ctx.Err()
			}
			if err := send(packets[i]); err != nil {
				return sent, err
			}
			sent++
			p.pacedPackets.Add(1)
			p.immediatePackets.Add(1)
		}
		return sent, nil
	}

	start := time.Now()
	sent := 0
	intervals := int64(n - 1)
	spreadNs := int64(spread)

	for i := 0; i < n; i++ {
		if i > 0 {
			targetOffset := time.Duration((spreadNs * int64(i)) / intervals)
			wait := targetOffset - time.Since(start)
			if wait > 0 {
				p.timer.Reset(wait)
				select {
				case <-p.timer.C:
				case <-p.preemptCh:
					p.timer.Stop()
					if p.gen.Load() != expectedGen {
						p.preemptedBursts.Add(1)
						return sent, ErrPacerPreempted
					}
				case <-ctxDone:
					p.timer.Stop()
					return sent, ctx.Err()
				}
			}
		}

		if p.gen.Load() != expectedGen {
			p.preemptedBursts.Add(1)
			return sent, ErrPacerPreempted
		}
		if ctx != nil && ctx.Err() != nil {
			return sent, ctx.Err()
		}
		if err := send(packets[i]); err != nil {
			return sent, err
		}
		sent++
		p.pacedPackets.Add(1)
	}

	elapsedUs := time.Since(start).Microseconds()
	if elapsedUs < 0 {
		elapsedUs = 0
	}
	p.totalSpreadUs.Add(uint64(elapsedUs))
	p.spreadBursts.Add(1)
	if sent > imm {
		p.burstDropsAvoided.Add(uint64(sent - imm))
	}
	return sent, nil
}

// Stats returns a thread-safe snapshot of PacketPacer telemetry.
func (p *PacketPacer) Stats() PacerStats {
	bursts := p.spreadBursts.Load()
	var avgSpread float64
	if bursts > 0 {
		avgSpread = float64(p.totalSpreadUs.Load()) / float64(bursts)
	}
	return PacerStats{
		PacedPackets:      p.pacedPackets.Load(),
		ImmediatePackets:  p.immediatePackets.Load(),
		SpreadBursts:      bursts,
		AvgSpreadUs:       avgSpread,
		BurstDropsAvoided: p.burstDropsAvoided.Load(),
		PreemptedBursts:   p.preemptedBursts.Load(),
		TargetBitrateBps:  p.bitrateSnap.Load(),
		TargetSpreadUs:    p.targetSpreadUs.Load(),
		LossRate:          math.Float64frombits(p.lossRateBits.Load()),
	}
}
