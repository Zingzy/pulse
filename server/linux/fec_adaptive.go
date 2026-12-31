package main

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

// FECFrameClass classifies a Pulse v8 frame for adaptive Cauchy parity budgeting.
type FECFrameClass uint8

const (
	FECFrameNormal       FECFrameClass = iota // standard P-frame
	FECFrameIDR                               // IDR keyframe
	FECFramePaintover                         // crisp-on-settle paintover frame
	FECFrameIntraRefresh                      // rolling intra-refresh P-frame
)

func (c FECFrameClass) String() string {
	switch c {
	case FECFrameNormal:
		return "normal"
	case FECFrameIDR:
		return "idr"
	case FECFramePaintover:
		return "paintover"
	case FECFrameIntraRefresh:
		return "intra_refresh"
	default:
		return "unknown"
	}
}

// FECRegime reports the active adaptive loss regime.
type FECRegime uint8

const (
	FECRegimeClean FECRegime = iota
	FECRegimeMild
	FECRegimeBursty
)

func (r FECRegime) String() string {
	switch r {
	case FECRegimeClean:
		return "clean"
	case FECRegimeMild:
		return "mild"
	case FECRegimeBursty:
		return "bursty"
	default:
		return "unknown"
	}
}

const (
	AdaptiveFECDefaultWindowFrames        = 64
	AdaptiveFECDefaultDecayCleanFrames    = 30
	AdaptiveFECDefaultMildLossMax         = 0.03
	AdaptiveFECDefaultMildParityRatio     = 0.15
	AdaptiveFECDefaultBurstLossMultiplier = 2.0
)

// AdaptiveFECConfig configures AdaptiveFECController.
type AdaptiveFECConfig struct {
	WindowFrames        int
	DecayCleanFrames    int
	MildLossMax         float64
	MildParityRatio     float64
	BurstLossMultiplier float64
}

// FECFeedback delivers ACK/NACK and per-shard loss/burst/RTT telemetry to AdaptiveFECController.
type FECFeedback struct {
	FrameID        uint32
	ShardsSent     int
	ShardsReceived int
	ShardsLost     int
	MaxBurst       int
	Outcomes       []bool // optional transmission-order loss flags (true = lost, false = received)
	RTTMs          float64
	JitterMs       float64
}

// FECPlan describes the shard layout chosen for one encoded frame.
type FECPlan struct {
	Class           FECFrameClass
	Regime          FECRegime
	BlockCount      int
	DataShards      int
	ParityShards    int
	MaxDataPerBlock int
	OverheadRatio   float64
}

// AdaptiveFECStats exposes thread-safe telemetry for AdaptiveFECController.
type AdaptiveFECStats struct {
	WindowLossRate    float64   `json:"window_loss_rate"`
	EffectiveLossRate float64   `json:"effective_loss_rate"`
	EffectiveBurst    float64   `json:"effective_burst"`
	MaxObservedBurst  int       `json:"max_observed_burst"`
	AvgRTTMs          float64   `json:"avg_rtt_ms"`
	MinRTTMs          float64   `json:"min_rtt_ms"`
	JitterMs          float64   `json:"jitter_ms"`
	CleanStreak       int       `json:"clean_streak"`
	Regime            FECRegime `json:"regime"`
	FramesEncoded     uint64    `json:"frames_encoded"`
	TotalDataShards   uint64    `json:"total_data_shards"`
	TotalParityShards uint64    `json:"total_parity_shards"`
	OverheadPct       float64   `json:"overhead_pct"`
}

// ScheduledShard pairs one interleaved 0x53 shard packet with its paced send offset.
type ScheduledShard struct {
	Packet   []byte
	Offset   time.Duration
	BlockIdx int
	ShardIdx int
	IsParity bool
}

type fecWindowSample struct {
	sent     int
	lost     int
	maxBurst int
}

// AdaptiveFECController wraps the GF(2^8) Cauchy engine in fec_cauchy.go with a burst-aware
// sliding-window loss controller (fast 1-frame attack, slow 30-clean-frame exponential decay).
type AdaptiveFECController struct {
	mu          sync.Mutex
	cfg         AdaptiveFECConfig
	decayFactor float64

	window   []fecWindowSample
	winIdx   int
	winCount int
	winSent  int
	winLost  int

	activeBurstRun   int
	effectiveLoss    float64
	effectiveBurst   float64
	maxObservedBurst int
	cleanStreak      int

	hasRTT    bool
	avgRTTMs  float64
	minRTTMs  float64
	lastRTTMs float64
	jitterMs  float64

	framesEncoded     uint64
	totalDataShards   uint64
	totalParityShards uint64
}

// NewAdaptiveFECController creates an AdaptiveFECController with safe defaults.
func NewAdaptiveFECController(cfg AdaptiveFECConfig) *AdaptiveFECController {
	if cfg.WindowFrames <= 0 {
		cfg.WindowFrames = AdaptiveFECDefaultWindowFrames
	}
	if cfg.DecayCleanFrames <= 0 {
		cfg.DecayCleanFrames = AdaptiveFECDefaultDecayCleanFrames
	}
	if cfg.MildLossMax <= 0 || cfg.MildLossMax >= 0.5 {
		cfg.MildLossMax = AdaptiveFECDefaultMildLossMax
	}
	if cfg.MildParityRatio <= 0 || cfg.MildParityRatio > 1.0 {
		cfg.MildParityRatio = AdaptiveFECDefaultMildParityRatio
	}
	if cfg.BurstLossMultiplier <= 0 {
		cfg.BurstLossMultiplier = AdaptiveFECDefaultBurstLossMultiplier
	}
	return &AdaptiveFECController{
		cfg:         cfg,
		decayFactor: math.Exp(-1.0 / float64(cfg.DecayCleanFrames)),
		window:      make([]fecWindowSample, cfg.WindowFrames),
	}
}

// RecordAck records a clean frame ACK with zero lost shards.
func (c *AdaptiveFECController) RecordAck(frameID uint32, sentShards int, rttMs float64) {
	if sentShards <= 0 {
		sentShards = 1
	}
	c.RecordFeedback(FECFeedback{
		FrameID:        frameID,
		ShardsSent:     sentShards,
		ShardsReceived: sentShards,
		ShardsLost:     0,
		MaxBurst:       0,
		RTTMs:          rttMs,
	})
}

// RecordNack records a loss/burst report from a returning NACK or receiver loss mask.
func (c *AdaptiveFECController) RecordNack(
	frameID uint32,
	sentShards int,
	lostShards int,
	maxBurst int,
	rttMs float64,
) {
	if sentShards <= 0 {
		sentShards = max(1, lostShards)
	}
	if lostShards < 0 {
		lostShards = 0
	}
	if lostShards > sentShards {
		lostShards = sentShards
	}
	c.RecordFeedback(FECFeedback{
		FrameID:        frameID,
		ShardsSent:     sentShards,
		ShardsReceived: sentShards - lostShards,
		ShardsLost:     lostShards,
		MaxBurst:       maxBurst,
		RTTMs:          rttMs,
	})
}

// RecordPacketOutcomes ingests an exact transmission-order packet loss sequence (true = lost).
func (c *AdaptiveFECController) RecordPacketOutcomes(frameID uint32, outcomes []bool, rttMs float64) {
	if len(outcomes) == 0 {
		return
	}
	c.RecordFeedback(FECFeedback{
		FrameID:  frameID,
		Outcomes: outcomes,
		RTTMs:    rttMs,
	})
}

// RecordFeedback updates the sliding-window loss rate, consecutive burst tracker, and RTT/jitter
// estimator using fast 1-frame attack on loss and slow exponential decay over 30 clean frames.
func (c *AdaptiveFECController) RecordFeedback(fb FECFeedback) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var sent, lost, frameBurst int
	if len(fb.Outcomes) > 0 {
		sent = len(fb.Outcomes)
		for _, isLost := range fb.Outcomes {
			if isLost {
				lost++
				c.activeBurstRun++
				if c.activeBurstRun > frameBurst {
					frameBurst = c.activeBurstRun
				}
			} else {
				c.activeBurstRun = 0
			}
		}
		if fb.MaxBurst > frameBurst {
			frameBurst = fb.MaxBurst
		}
	} else {
		sent = fb.ShardsSent
		if sent < 0 {
			sent = 0
		}
		switch {
		case fb.ShardsLost > 0:
			lost = fb.ShardsLost
		case fb.ShardsReceived > 0 && fb.ShardsReceived < sent:
			lost = sent - fb.ShardsReceived
		}
		if sent == 0 && lost > 0 {
			sent = lost
		}
		if lost > sent {
			lost = sent
		}
		frameBurst = fb.MaxBurst
		if lost > 0 && frameBurst <= 0 {
			frameBurst = 1
		}
		if frameBurst > lost && lost > 0 {
			frameBurst = lost
		}
		if lost == 0 {
			c.activeBurstRun = 0
		} else if lost == sent {
			c.activeBurstRun += lost
			if c.activeBurstRun > frameBurst {
				frameBurst = c.activeBurstRun
			}
		} else {
			c.activeBurstRun = 0
		}
	}

	if fb.RTTMs > 0 && !math.IsNaN(fb.RTTMs) && !math.IsInf(fb.RTTMs, 0) {
		if !c.hasRTT {
			c.hasRTT = true
			c.avgRTTMs = fb.RTTMs
			c.minRTTMs = fb.RTTMs
			c.lastRTTMs = fb.RTTMs
		} else {
			delta := math.Abs(fb.RTTMs - c.lastRTTMs)
			c.jitterMs += (delta - c.jitterMs) / 16.0
			c.avgRTTMs = 0.875*c.avgRTTMs + 0.125*fb.RTTMs
			if fb.RTTMs < c.minRTTMs {
				c.minRTTMs = fb.RTTMs
			}
			c.lastRTTMs = fb.RTTMs
		}
	}
	if fb.JitterMs > 0 && !math.IsNaN(fb.JitterMs) && !math.IsInf(fb.JitterMs, 0) {
		if c.jitterMs == 0 {
			c.jitterMs = fb.JitterMs
		} else {
			c.jitterMs = 0.75*c.jitterMs + 0.25*fb.JitterMs
		}
	}

	if sent <= 0 {
		return
	}

	if c.winCount == len(c.window) {
		evicted := c.window[c.winIdx]
		c.winSent -= evicted.sent
		c.winLost -= evicted.lost
	} else {
		c.winCount++
	}
	c.window[c.winIdx] = fecWindowSample{
		sent:     sent,
		lost:     lost,
		maxBurst: frameBurst,
	}
	c.winIdx = (c.winIdx + 1) % len(c.window)
	c.winSent += sent
	c.winLost += lost

	winLoss := c.windowLossLocked()
	frameLoss := float64(lost) / float64(sent)

	if lost > 0 || frameBurst > 0 {
		c.cleanStreak = 0
		if frameBurst > c.maxObservedBurst {
			c.maxObservedBurst = frameBurst
		}
		targetLoss := math.Max(frameLoss, winLoss)
		if targetLoss >= c.effectiveLoss {
			// Fast attack: react in 1 frame.
			c.effectiveLoss = targetLoss
		} else {
			c.effectiveLoss = math.Max(winLoss, 0.90*c.effectiveLoss+0.10*targetLoss)
		}
		if float64(frameBurst) >= c.effectiveBurst {
			// Fast attack on consecutive burst length.
			c.effectiveBurst = float64(frameBurst)
		} else {
			c.effectiveBurst = math.Max(float64(frameBurst), c.effectiveBurst*c.decayFactor)
		}
		return
	}

	c.cleanStreak++
	if c.cleanStreak >= c.cfg.DecayCleanFrames {
		c.effectiveLoss = 0
		c.effectiveBurst = 0
		return
	}
	c.effectiveLoss *= c.decayFactor
	c.effectiveBurst *= c.decayFactor
	if c.effectiveLoss < 0.002 && c.effectiveBurst < 0.5 {
		c.effectiveLoss = 0
		c.effectiveBurst = 0
	}
}

func (c *AdaptiveFECController) windowLossLocked() float64 {
	if c.winSent <= 0 {
		return 0
	}
	return float64(c.winLost) / float64(c.winSent)
}

func (c *AdaptiveFECController) desiredParityUncappedLocked(k int, class FECFrameClass) (int, FECRegime) {
	if c.effectiveLoss <= 1e-6 && c.effectiveBurst <= 1e-6 {
		if class == FECFrameIDR || class == FECFramePaintover {
			return 1, FECRegimeClean
		}
		return 0, FECRegimeClean
	}

	if c.effectiveLoss <= c.cfg.MildLossMax && c.effectiveBurst < 2.0 {
		m := max(1, int(math.Ceil(float64(k)*c.cfg.MildParityRatio)))
		return m, FECRegimeMild
	}

	burstLen := int(math.Ceil(c.effectiveBurst))
	if burstLen < 1 {
		burstLen = 1
	}
	byBurst := burstLen + 1
	byRate := int(math.Ceil(float64(k) * c.effectiveLoss * c.cfg.BurstLossMultiplier))
	m := max(byBurst, byRate)
	if m < 1 {
		m = 1
	}
	return m, FECRegimeBursty
}

func (c *AdaptiveFECController) computeShardsLocked(k int, class FECFrameClass) (int, int, FECRegime) {
	if k < 1 {
		k = 1
	}
	if k > StripeMaxShards {
		k = StripeMaxShards
	}
	maxM := min(k, min(StripeMaxParity, StripeMaxShards-k))
	if maxM < 0 {
		maxM = 0
	}
	m, regime := c.desiredParityUncappedLocked(k, class)
	if m > maxM {
		m = maxM
	}
	return k, m, regime
}

func (c *AdaptiveFECController) maxDataShardsPerBlockLocked(class FECFrameClass) int {
	best := 1
	for k := 1; k <= 24; k++ {
		desiredM, _ := c.desiredParityUncappedLocked(k, class)
		cappedByK := min(k, StripeMaxParity)
		if desiredM > cappedByK {
			desiredM = cappedByK
		}
		if k+desiredM <= StripeMaxShards {
			best = k
		}
	}
	return best
}

// ComputeShards returns the exact (dataShards K, parityShards M) pair for a single Cauchy block
// under the current link regime and frame class.
func (c *AdaptiveFECController) ComputeShards(dataShards int, class FECFrameClass) (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k, m, _ := c.computeShardsLocked(dataShards, class)
	return k, m
}

// PlanFrame computes the multi-block Cauchy shard budget for a frame of frameBytes bytes.
func (c *AdaptiveFECController) PlanFrame(frameBytes int, class FECFrameClass) FECPlan {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.planFrameLocked(frameBytes, class)
}

func (c *AdaptiveFECController) planFrameLocked(frameBytes int, class FECFrameClass) FECPlan {
	if frameBytes <= 0 {
		return FECPlan{Class: class, Regime: c.regimeLocked()}
	}
	maxK := c.maxDataShardsPerBlockLocked(class)
	maxBlockBytes := maxK * UDPFECAlignedShardMax
	blockCount := (frameBytes + maxBlockBytes - 1) / maxBlockBytes
	if blockCount > UDPFECMaxBlocks {
		blockCount = UDPFECMaxBlocks
	}

	totalK := 0
	totalM := 0
	regime := FECRegimeClean
	for b := range blockCount {
		start := b * maxBlockBytes
		end := min(start+maxBlockBytes, frameBytes)
		blockLen := end - start
		k := (blockLen + UDPFECAlignedShardMax - 1) / UDPFECAlignedShardMax
		if k < 1 {
			k = 1
		}
		if k > maxK {
			k = maxK
		}
		bk, bm, br := c.computeShardsLocked(k, class)
		totalK += bk
		totalM += bm
		regime = br
	}

	var overhead float64
	if totalK > 0 {
		overhead = float64(totalM) / float64(totalK)
	}
	return FECPlan{
		Class:           class,
		Regime:          regime,
		BlockCount:      blockCount,
		DataShards:      totalK,
		ParityShards:    totalM,
		MaxDataPerBlock: maxK,
		OverheadRatio:   overhead,
	}
}

func (c *AdaptiveFECController) regimeLocked() FECRegime {
	if c.effectiveLoss <= 1e-6 && c.effectiveBurst <= 1e-6 {
		return FECRegimeClean
	}
	if c.effectiveLoss <= c.cfg.MildLossMax && c.effectiveBurst < 2.0 {
		return FECRegimeMild
	}
	return FECRegimeBursty
}

// EncodeFrame packetizes rawWire into MTU-safe (<= 1150 B) 0x53 Cauchy-coded UDP/QUIC datagrams
// using the current adaptive (K, M) budget and updates encoder overhead counters.
func (c *AdaptiveFECController) EncodeFrame(
	rawWire []byte,
	epoch uint32,
	frameID uint32,
	class FECFrameClass,
) ([][]byte, FECPlan, error) {
	totalLen := len(rawWire)
	if totalLen == 0 {
		return nil, FECPlan{Class: class}, errors.New("v8-fec: empty frame")
	}

	c.mu.Lock()
	maxK := c.maxDataShardsPerBlockLocked(class)
	maxBlockBytes := maxK * UDPFECAlignedShardMax
	blockCount := (totalLen + maxBlockBytes - 1) / maxBlockBytes
	if blockCount > UDPFECMaxBlocks {
		c.mu.Unlock()
		return nil, FECPlan{}, errors.New("v8-fec: frame exceeds max UDP FEC capacity")
	}

	blockKs := make([]int, blockCount)
	blockMs := make([]int, blockCount)
	totalK := 0
	totalM := 0
	regime := FECRegimeClean
	for b := range blockCount {
		start := b * maxBlockBytes
		end := min(start+maxBlockBytes, totalLen)
		k := (end - start + UDPFECAlignedShardMax - 1) / UDPFECAlignedShardMax
		if k < 1 {
			k = 1
		}
		if k > maxK {
			k = maxK
		}
		bk, bm, br := c.computeShardsLocked(k, class)
		blockKs[b] = bk
		blockMs[b] = bm
		totalK += bk
		totalM += bm
		regime = br
	}
	c.framesEncoded++
	c.totalDataShards += uint64(totalK)
	c.totalParityShards += uint64(totalM)
	c.mu.Unlock()

	isKey := class == FECFrameIDR
	allPkts := make([][]byte, 0, totalK+totalM)
	for b := range blockCount {
		start := b * maxBlockBytes
		end := min(start+maxBlockBytes, totalLen)
		pkts, err := encodeStripeBlockShards(
			rawWire[start:end],
			epoch,
			frameID,
			uint32(totalLen),
			isKey,
			blockKs[b],
			blockMs[b],
			b,
			blockCount,
			StripeFlagUDPFEC,
		)
		if err != nil {
			return nil, FECPlan{}, err
		}
		allPkts = append(allPkts, pkts...)
	}

	var overhead float64
	if totalK > 0 {
		overhead = float64(totalM) / float64(totalK)
	}
	plan := FECPlan{
		Class:           class,
		Regime:          regime,
		BlockCount:      blockCount,
		DataShards:      totalK,
		ParityShards:    totalM,
		MaxDataPerBlock: maxK,
		OverheadRatio:   overhead,
	}
	return allPkts, plan, nil
}

// EncodeFrameInterleaved encodes rawWire with adaptive Cauchy FEC and interleaves shards across
// blocks and data/parity positions so short Wi-Fi fades never cluster inside one block.
func (c *AdaptiveFECController) EncodeFrameInterleaved(
	rawWire []byte,
	epoch uint32,
	frameID uint32,
	class FECFrameClass,
) ([][]byte, FECPlan, error) {
	pkts, plan, err := c.EncodeFrame(rawWire, epoch, frameID, class)
	if err != nil {
		return nil, plan, err
	}
	return InterleaveShards(pkts), plan, nil
}

// Stats returns a thread-safe snapshot of adaptive FEC telemetry.
func (c *AdaptiveFECController) Stats() AdaptiveFECStats {
	c.mu.Lock()
	defer c.mu.Unlock()

	var overheadPct float64
	if c.totalDataShards > 0 {
		overheadPct = float64(c.totalParityShards) * 100.0 / float64(c.totalDataShards)
	}
	return AdaptiveFECStats{
		WindowLossRate:    c.windowLossLocked(),
		EffectiveLossRate: c.effectiveLoss,
		EffectiveBurst:    c.effectiveBurst,
		MaxObservedBurst:  c.maxObservedBurst,
		AvgRTTMs:          c.avgRTTMs,
		MinRTTMs:          c.minRTTMs,
		JitterMs:          c.jitterMs,
		CleanStreak:       c.cleanStreak,
		Regime:            c.regimeLocked(),
		FramesEncoded:     c.framesEncoded,
		TotalDataShards:   c.totalDataShards,
		TotalParityShards: c.totalParityShards,
		OverheadPct:       overheadPct,
	}
}

func interleaveDataAndParity(dataPkts, parityPkts [][]byte) [][]byte {
	k := len(dataPkts)
	m := len(parityPkts)
	if m == 0 {
		out := make([][]byte, k)
		copy(out, dataPkts)
		return out
	}
	if k == 0 {
		out := make([][]byte, m)
		copy(out, parityPkts)
		return out
	}

	out := make([][]byte, 0, k+m)
	di, pi := 0, 0
	for len(out) < k+m {
		// Emit systematic shards first, spacing parity shards evenly so a tail fade never
		// wipes out all parity at once.
		if di < k && (pi >= m || (di+1)*m <= (pi+1)*k) {
			out = append(out, dataPkts[di])
			di++
		} else if pi < m {
			out = append(out, parityPkts[pi])
			pi++
		}
	}
	return out
}

// InterleaveShards spreads parity shards uniformly among data shards inside each Cauchy block
// and round-robins across blocks for multi-block frames. This minimizes consecutive shard losses
// within any single Cauchy block during a short Wi-Fi fade.
func InterleaveShards(pkts [][]byte) [][]byte {
	n := len(pkts)
	if n <= 2 {
		out := make([][]byte, n)
		copy(out, pkts)
		return out
	}

	maxBlockIdx := 0
	var fallback [][]byte
	dataByBlock := make(map[int][][]byte)
	parityByBlock := make(map[int][][]byte)

	for _, pkt := range pkts {
		hdr, _, err := DecodeStripeHeader(pkt)
		if err != nil {
			fallback = append(fallback, pkt)
			continue
		}
		bIdx := hdr.BlockIdx()
		if bIdx > maxBlockIdx {
			maxBlockIdx = bIdx
		}
		if (hdr.Flags & StripeFlagParity) != 0 {
			parityByBlock[bIdx] = append(parityByBlock[bIdx], pkt)
		} else {
			dataByBlock[bIdx] = append(dataByBlock[bIdx], pkt)
		}
	}

	blockCount := maxBlockIdx + 1
	perBlock := make([][][]byte, blockCount)
	maxLen := 0
	for b := range blockCount {
		perBlock[b] = interleaveDataAndParity(dataByBlock[b], parityByBlock[b])
		if len(perBlock[b]) > maxLen {
			maxLen = len(perBlock[b])
		}
	}

	out := make([][]byte, 0, n)
	for pos := range maxLen {
		for b := range blockCount {
			if pos < len(perBlock[b]) {
				out = append(out, perBlock[b][pos])
			}
		}
	}
	out = append(out, fallback...)
	return out
}

// PlanShardSchedule interleaves pkts and computes transmit-time offsets bounded by
// frameInterval * PacerDefaultFrameFraction (45% of one frame interval, <= 7.5 ms at 60 fps)
// so large bursts spread across time to survive short Wi-Fi fades without breaking cadence.
func PlanShardSchedule(
	pkts [][]byte,
	frameInterval time.Duration,
	estimatedFadeMs float64,
) []ScheduledShard {
	interleaved := InterleaveShards(pkts)
	n := len(interleaved)
	if n == 0 {
		return nil
	}
	if frameInterval <= 0 {
		frameInterval = time.Second / PacerDefaultFPS
	}

	maxSpread := time.Duration(float64(frameInterval) * PacerDefaultFrameFraction)
	var spread time.Duration
	if n > PacerDefaultImmediateThreshold && maxSpread > 0 {
		target := PacerDefaultTargetSpread
		if estimatedFadeMs > 0 {
			fadeSpread := time.Duration(estimatedFadeMs * 0.33 * float64(time.Millisecond))
			if fadeSpread > target {
				target = fadeSpread
			}
		}
		if target < PacerDefaultMinSpread {
			target = PacerDefaultMinSpread
		}
		if target > maxSpread {
			target = maxSpread
		}
		spread = target
	}

	schedule := make([]ScheduledShard, n)
	for i, pkt := range interleaved {
		var off time.Duration
		if n > 1 && spread > 0 {
			off = time.Duration((int64(spread) * int64(i)) / int64(n-1))
		}
		entry := ScheduledShard{
			Packet: pkt,
			Offset: off,
		}
		if hdr, _, err := DecodeStripeHeader(pkt); err == nil {
			entry.BlockIdx = hdr.BlockIdx()
			entry.ShardIdx = int(hdr.ShardIdx)
			entry.IsParity = (hdr.Flags & StripeFlagParity) != 0
		}
		schedule[i] = entry
	}
	return schedule
}

// PaceInterleavedBurst interleaves 0x53 FEC shards and transmits them via pacer (or directly if nil).
func PaceInterleavedBurst(
	ctx context.Context,
	pacer *PacketPacer,
	pkts [][]byte,
	send func([]byte) error,
) (int, error) {
	if len(pkts) == 0 || send == nil {
		return 0, nil
	}
	interleaved := InterleaveShards(pkts)
	if pacer == nil {
		sent := 0
		for _, pkt := range interleaved {
			if ctx != nil && ctx.Err() != nil {
				return sent, ctx.Err()
			}
			if err := send(pkt); err != nil {
				return sent, err
			}
			sent++
		}
		return sent, nil
	}
	return pacer.PaceBurst(ctx, interleaved, send)
}

// AdaptivePlayoutPacer smooths micro-jitter on arriving decoded frames using a bounded adaptive
// dejitter cushion (capped at maxCushionMs, default 16 ms = 1 frame at 60 fps). Early frames wait
// briefly to align with the recent arrival envelope; late frames render immediately with 0 added delay.
type AdaptivePlayoutPacer struct {
	maxCushionMs float64
	minLatMs     float64
	hasMin       bool
	ring         []float64
	ringIdx      int
	ringCount    int
	lastDispMs   float64
	hasDisp      bool
}

// NewAdaptivePlayoutPacer creates a receiver playout smoother bounded by maxCushionMs.
func NewAdaptivePlayoutPacer(maxCushionMs float64) *AdaptivePlayoutPacer {
	if maxCushionMs <= 0 {
		maxCushionMs = 16.0
	}
	return &AdaptivePlayoutPacer{
		maxCushionMs: maxCushionMs,
		ring:         make([]float64, 32),
	}
}

// ScheduleDisplay computes the smoothed monotonic display timestamp (ms) for a frame generated at
// genMs and decoded at arriveMs.
func (p *AdaptivePlayoutPacer) ScheduleDisplay(genMs, arriveMs float64) float64 {
	lat := arriveMs - genMs
	if lat < 0 {
		lat = 0
	}
	if !p.hasMin || lat < p.minLatMs {
		p.minLatMs = lat
		p.hasMin = true
	} else {
		// Slowly relax minimum baseline so path changes do not pin stale minimums forever.
		p.minLatMs += 0.002 * (lat - p.minLatMs)
	}

	excess := lat - p.minLatMs
	if excess < 0 {
		excess = 0
	}
	p.ring[p.ringIdx] = excess
	p.ringIdx = (p.ringIdx + 1) % len(p.ring)
	if p.ringCount < len(p.ring) {
		p.ringCount++
	}

	// Pick the 90th-percentile recent excess delay, capped strictly at maxCushionMs (<= 1 frame).
	cushion := 0.0
	if p.ringCount >= 4 {
		var tmp [32]float64
		n := p.ringCount
		copy(tmp[:n], p.ring[:n])
		// Insertion sort on <= 32 floats (zero allocations).
		for i := 1; i < n; i++ {
			v := tmp[i]
			j := i - 1
			for j >= 0 && tmp[j] > v {
				tmp[j+1] = tmp[j]
				j--
			}
			tmp[j+1] = v
		}
		idx := (n*9 + 9) / 10
		if idx >= n {
			idx = n - 1
		}
		cushion = tmp[idx]
		if cushion > p.maxCushionMs {
			cushion = p.maxCushionMs
		}
	}

	targetDisp := genMs + p.minLatMs + cushion
	disp := arriveMs
	if targetDisp > disp {
		disp = targetDisp
	}
	if p.hasDisp && disp < p.lastDispMs {
		disp = p.lastDispMs
	}
	p.lastDispMs = disp
	p.hasDisp = true
	return disp
}
