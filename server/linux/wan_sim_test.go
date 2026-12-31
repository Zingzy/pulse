package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// gilbertElliottInterval represents one continuous-time GOOD or BAD Markov dwell interval.
type gilbertElliottInterval struct {
	startMs float64
	endMs   float64
	bad     bool
}

// gilbertElliottProfile defines a realistic 2-state Markov Wi-Fi/WAN loss + jitter profile.
type gilbertElliottProfile struct {
	Name        string
	BaseRTTMs   float64
	JitterMax   float64 // ±25 ms peak Wi-Fi jitter envelope
	JitterStd   float64 // per-packet Gaussian std dev in GOOD state
	BadJitterSD float64 // elevated per-packet MAC-retry jitter std dev during BAD fades (capped at ±25 ms)
	PGood       float64 // packet loss probability in GOOD state
	PBad        float64 // packet loss probability in BAD state
	MeanGoodMs  float64 // mean GOOD dwell duration (ms); <=0 means stay in GOOD
	MeanBadMs   float64 // mean BAD fade duration (ms, typically 10–30 ms)
}

// gilbertElliottChannel provides a shared, deterministic continuous-time Markov fade timeline
// so all 4 transport stacks experience identical Wi-Fi fade windows at identical timestamps.
type gilbertElliottChannel struct {
	profile   gilbertElliottProfile
	intervals []gilbertElliottInterval
}

func newGilbertElliottChannel(profile gilbertElliottProfile, durationMs float64, seed int64) *gilbertElliottChannel {
	ch := &gilbertElliottChannel{profile: profile}
	if profile.MeanBadMs <= 0 || profile.MeanGoodMs <= 0 {
		ch.intervals = []gilbertElliottInterval{{startMs: 0, endMs: durationMs + 60000, bad: false}}
		return ch
	}

	rng := rand.New(rand.NewSource(seed))
	// Start cleanly for the first 35ms (2 frames) so initial bootstrap reflects steady-state streaming,
	// then alternate exponentially distributed GOOD/BAD Wi-Fi intervals.
	t := 0.0
	bad := false
	limit := durationMs + 60000.0
	for t < limit {
		var mean float64
		if bad {
			mean = profile.MeanBadMs
		} else {
			mean = profile.MeanGoodMs
		}
		dwell := rng.ExpFloat64() * mean
		if bad {
			// Clamp Wi-Fi fades to realistic 8–35 ms envelopes.
			if dwell < 8.0 {
				dwell = 8.0
			}
			if dwell > 35.0 {
				dwell = 35.0
			}
		} else if dwell < 5.0 {
			dwell = 5.0
		}
		if t == 0.0 && dwell < 35.0 {
			dwell = 35.0
		}
		nextT := t + dwell
		ch.intervals = append(ch.intervals, gilbertElliottInterval{
			startMs: t,
			endMs:   nextT,
			bad:     bad,
		})
		t = nextT
		bad = !bad
	}
	return ch
}

func (ch *gilbertElliottChannel) isBadAt(tMs float64) bool {
	idx := sort.Search(len(ch.intervals), func(i int) bool {
		return ch.intervals[i].endMs > tMs
	})
	if idx < len(ch.intervals) {
		return ch.intervals[idx].bad
	}
	return false
}

// samplePacket evaluates drop probability and one-way arrival time for one packet transmitted at sendMs.
func (ch *gilbertElliottChannel) samplePacket(rng *rand.Rand, sendMs float64) (dropped bool, arriveMs float64) {
	bad := ch.isBadAt(sendMs)
	pDrop := ch.profile.PGood
	if bad {
		pDrop = ch.profile.PBad
	}
	if pDrop > 0 && rng.Float64() < pDrop {
		return true, 0
	}

	oneWay := ch.profile.BaseRTTMs * 0.5
	sd := ch.profile.JitterStd
	if bad && ch.profile.BadJitterSD > sd {
		sd = ch.profile.BadJitterSD
	}
	jitter := rng.NormFloat64() * sd
	if jitter < -ch.profile.JitterMax {
		jitter = -ch.profile.JitterMax
	}
	if jitter > ch.profile.JitterMax {
		jitter = ch.profile.JitterMax
	}
	delay := oneWay + jitter
	if delay < 1.0 {
		delay = 1.0
	}
	return false, sendMs + delay
}

type wanStackMetrics struct {
	StackName          string
	FramesTotal        int
	FramesDelivered    int
	FramesLost         int
	LossAffectedFrames int
	FECRecoveredFrames int
	TotalPacketsSent   int
	TotalPacketsLost   int
	PayloadBytes       int64
	WireBytes          int64
	P50LatencyMs       float64
	P95LatencyMs       float64
	P99LatencyMs       float64
	JitterMs           float64
	MaxFreezeMs        float64
	FreezesOver100Ms   int
	PeakFrameBytes     int
}

func (m wanStackMetrics) PacketLossPct() float64 {
	if m.TotalPacketsSent == 0 {
		return 0
	}
	return float64(m.TotalPacketsLost) * 100.0 / float64(m.TotalPacketsSent)
}

func (m wanStackMetrics) OverheadPct() float64 {
	if m.PayloadBytes == 0 {
		return 0
	}
	ov := float64(m.WireBytes-m.PayloadBytes) * 100.0 / float64(m.PayloadBytes)
	if ov < 0 {
		return 0
	}
	return ov
}

func (m wanStackMetrics) DeliveredPct() float64 {
	if m.FramesTotal == 0 {
		return 0
	}
	return float64(m.FramesDelivered) * 100.0 / float64(m.FramesTotal)
}

func (m wanStackMetrics) FECRecoveryPct() float64 {
	if m.LossAffectedFrames == 0 {
		return 100.0
	}
	return float64(m.FECRecoveredFrames) * 100.0 / float64(m.LossAffectedFrames)
}

func percentileFloat64(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[len(sorted)-1]
	}
	pos := (p / 100.0) * float64(len(sorted)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	frac := pos - float64(lo)
	return sorted[lo]*(1-frac) + sorted[hi]*frac
}

func finalizeDeliveryMetrics(
	m *wanStackMetrics,
	frameIntervalMs float64,
	genTimesMs []float64,
	dispTimesMs []float64,
	delivered []bool,
) {
	// Every stack receives the exact same bounded <= 16 ms (1-frame) receiver dejitter pacer
	// so comparisons are strictly apples-to-apples while reflecting real WebCodecs VSync playout.
	playout := NewAdaptivePlayoutPacer(16.0)
	latencies := make([]float64, 0, len(genTimesMs))
	var rfcJitter float64
	var rfcJitterSum float64
	var rfcJitterCnt int
	hasPrev := false
	var prevLat float64
	var lastValidDisp float64
	hasValidDisp := false

	for i := range genTimesMs {
		if !delivered[i] {
			m.FramesLost++
			continue
		}
		m.FramesDelivered++
		disp := playout.ScheduleDisplay(genTimesMs[i], dispTimesMs[i])
		lat := disp - genTimesMs[i]
		if lat < 0 {
			lat = 0
		}
		latencies = append(latencies, lat)

		if hasValidDisp {
			gap := disp - lastValidDisp
			freeze := gap - frameIntervalMs
			if freeze < 0 {
				freeze = 0
			}
			if freeze > m.MaxFreezeMs {
				m.MaxFreezeMs = freeze
			}
			if gap > 100.0 {
				m.FreezesOver100Ms++
			}
		}
		lastValidDisp = disp
		hasValidDisp = true

		if hasPrev {
			// RFC 3550 smoothed inter-frame arrival jitter averaged over the full 300-frame session.
			diff := math.Abs(lat - prevLat)
			rfcJitter += (diff - rfcJitter) / 16.0
			rfcJitterSum += rfcJitter
			rfcJitterCnt++
		}
		prevLat = lat
		hasPrev = true
	}

	// Account for total stream blackout (0 frames decoded) or trailing freeze at stream end.
	totalDurationMs := float64(len(genTimesMs)) * frameIntervalMs
	if !hasValidDisp {
		m.MaxFreezeMs = totalDurationMs
		m.FreezesOver100Ms = 1
		return
	}
	endTime := genTimesMs[len(genTimesMs)-1] + frameIntervalMs + 40.0
	if tailGap := endTime - lastValidDisp; tailGap > 100.0 {
		m.FreezesOver100Ms++
		if tailGap-frameIntervalMs > m.MaxFreezeMs {
			m.MaxFreezeMs = tailGap - frameIntervalMs
		}
	}

	sort.Float64s(latencies)
	m.P50LatencyMs = percentileFloat64(latencies, 50)
	m.P95LatencyMs = percentileFloat64(latencies, 95)
	m.P99LatencyMs = percentileFloat64(latencies, 99)
	if rfcJitterCnt > 0 {
		m.JitterMs = rfcJitterSum / float64(rfcJitterCnt)
	}
}

// buildSyntheticFrameSizes builds 300 realistic variable-size Pulse v8 frames (5s @ 60fps).
// Traditional GOP emits 90 KB IDR every 60 frames + ~10 KB P-frames.
// Intra-Refresh emits uniform 10–16 KB frames with zero 90 KB IDR bombs.
func buildSyntheticFrameSizes(nFrames int, intraRefresh bool, seed int64) ([]int, []bool) {
	rng := rand.New(rand.NewSource(seed))
	sizes := make([]int, nFrames)
	isKey := make([]bool, nFrames)
	for f := range nFrames {
		if intraRefresh {
			if f == 0 {
				sizes[f] = 16 * 1024
				isKey[f] = true
			} else {
				// Uniform ~12–16 KB rolling intra-refresh frames (zero 90 KB spikes).
				sizes[f] = 12*1024 + rng.Intn(4*1024+1)
				isKey[f] = false
			}
		} else {
			if f%60 == 0 {
				sizes[f] = 90 * 1024
				isKey[f] = true
			} else {
				// Realistic ~8–12 KB variable P-frames (mean 10 KB).
				sizes[f] = 8*1024 + rng.Intn(4*1024+1)
				isKey[f] = false
			}
		}
	}
	return sizes, isKey
}

// Stack 1: Raw TCP (Head-of-Line blocked, AIMD congestion control, 90 KB IDR + 10 KB P).
func simulateRawTCP(
	ch *gilbertElliottChannel,
	nFrames int,
	frameIntervalMs float64,
	seed int64,
) wanStackMetrics {
	rng := rand.New(rand.NewSource(seed))
	sizes, _ := buildSyntheticFrameSizes(nFrames, false, 1001)

	m := wanStackMetrics{
		StackName:   "1. Raw TCP (HoL)",
		FramesTotal: nFrames,
	}
	genTimes := make([]float64, nFrames)
	dispTimes := make([]float64, nFrames)
	delivered := make([]bool, nFrames)

	const mss = UDPFECAlignedShardMax // 1120 B payload per segment (apples-to-apples with QUIC shards)
	const linkMbps = 40.0
	pktSerialMs := (float64(mss+40) * 8.0) / (linkMbps * 1000.0)

	cwnd := 20.0
	ssthresh := 64.0
	nextSendCursor := 0.0
	holBlockedUntil := 0.0
	rtoBaseMs := math.Max(200.0, ch.profile.BaseRTTMs+4.0*ch.profile.JitterStd)

	for f := range nFrames {
		genMs := float64(f) * frameIntervalMs
		genTimes[f] = genMs
		frameBytes := sizes[f]
		if frameBytes > m.PeakFrameBytes {
			m.PeakFrameBytes = frameBytes
		}
		m.PayloadBytes += int64(frameBytes)

		segs := (frameBytes + mss - 1) / mss
		sendStart := math.Max(genMs, nextSendCursor)
		frameDoneMs := sendStart
		lossesInFrame := 0

		// Pipeline segments up to current TCP cwnd; extra flights wait for ACK clocking.
		flightSlots := math.Max(4.0, math.Floor(cwnd))
		txCursor := sendStart

		for s := range segs {
			segBytes := mss
			if rem := frameBytes - s*mss; rem < segBytes {
				segBytes = rem
			}
			if s > 0 && s%int(flightSlots) == 0 {
				txCursor += ch.profile.BaseRTTMs * 0.25
			}
			tTx := txCursor
			txCursor += pktSerialMs

			m.TotalPacketsSent++
			m.WireBytes += int64(segBytes)

			dropped, arrMs := ch.samplePacket(rng, tTx)
			if !dropped {
				if arrMs > frameDoneMs {
					frameDoneMs = arrMs
				}
				continue
			}

			// Segment dropped: TCP must retransmit in-order (HoL blocks this frame and all following frames).
			lossesInFrame++
			m.TotalPacketsLost++

			// Fast retransmit (1 RTT) for isolated loss; RTO backoff when multiple segments drop in one window.
			retxDelay := ch.profile.BaseRTTMs
			if lossesInFrame >= 2 {
				retxDelay = rtoBaseMs
			}
			retxAt := tTx + retxDelay
			for attempts := 0; attempts < 8; attempts++ {
				m.TotalPacketsSent++
				m.WireBytes += int64(segBytes)
				rDrop, rArr := ch.samplePacket(rng, retxAt)
				if !rDrop {
					if rArr > frameDoneMs {
						frameDoneMs = rArr
					}
					break
				}
				m.TotalPacketsLost++
				retxAt += math.Min(1000.0, rtoBaseMs*math.Pow(1.5, float64(attempts)))
			}
		}

		if lossesInFrame > 0 {
			m.LossAffectedFrames++
			ssthresh = math.Max(4.0, cwnd/2.0)
			cwnd = ssthresh
		} else {
			if cwnd < ssthresh {
				cwnd = math.Min(ssthresh, cwnd+float64(segs)*0.5)
			} else {
				cwnd = math.Min(64.0, cwnd+1.0)
			}
		}

		// Head-of-Line ordering: frame f cannot be delivered to decoder until frame f-1 is complete.
		if holBlockedUntil > frameDoneMs {
			frameDoneMs = holBlockedUntil
		}
		holBlockedUntil = frameDoneMs
		// Keep send-buffer pacing bounded so subsequent frames enter TCP's live congestion pipe.
		nextSendCursor = math.Min(txCursor, genMs+frameIntervalMs*2.0)

		dispTimes[f] = frameDoneMs
		delivered[f] = true
	}

	finalizeDeliveryMetrics(&m, frameIntervalMs, genTimes, dispTimes, delivered)
	return m
}

// Stack 2: QUIC Unreliable Datagrams (no FEC, 1-RTT NACK -> 90 KB IDR keyframe stall).
func simulateQUICUnreliableNoFEC(
	ch *gilbertElliottChannel,
	nFrames int,
	frameIntervalMs float64,
	seed int64,
) wanStackMetrics {
	rng := rand.New(rand.NewSource(seed))
	sizes, isKeys := buildSyntheticFrameSizes(nFrames, false, 1001)

	m := wanStackMetrics{
		StackName:   "2. QUIC Unrel (No FEC)",
		FramesTotal: nFrames,
	}
	genTimes := make([]float64, nFrames)
	dispTimes := make([]float64, nFrames)
	delivered := make([]bool, nFrames)

	const mtuPayload = UDPFECAlignedShardMax
	needIDR := false
	nackReadyAt := math.Inf(1)
	nackInFlight := false

	for f := range nFrames {
		genMs := float64(f) * frameIntervalMs
		genTimes[f] = genMs

		frameBytes := sizes[f]
		isKey := isKeys[f]
		if nackInFlight && genMs >= nackReadyAt {
			// Host received NACK and forces a 90 KB IDR recovery bomb.
			frameBytes = 90 * 1024
			isKey = true
			nackInFlight = false
			nackReadyAt = math.Inf(1)
		}
		if frameBytes > m.PeakFrameBytes {
			m.PeakFrameBytes = frameBytes
		}
		m.PayloadBytes += int64(frameBytes)

		pkts := (frameBytes + mtuPayload - 1) / mtuPayload
		spreadMs := math.Min(7.5, float64(pkts)*0.25)
		if pkts <= 2 {
			spreadMs = 0
		}

		lost := 0
		maxArr := 0.0
		for i := range pkts {
			var off float64
			if pkts > 1 && spreadMs > 0 {
				off = spreadMs * float64(i) / float64(pkts-1)
			}
			pktBytes := mtuPayload
			if rem := frameBytes - i*mtuPayload; rem < pktBytes {
				pktBytes = rem
			}
			m.TotalPacketsSent++
			m.WireBytes += int64(pktBytes)
			dropped, arr := ch.samplePacket(rng, genMs+off)
			if dropped {
				lost++
				m.TotalPacketsLost++
			} else if arr > maxArr {
				maxArr = arr
			}
		}

		if lost > 0 {
			m.LossAffectedFrames++
			needIDR = true
			if !nackInFlight {
				// Receiver detects gap after one-way delay + frame timeout, sends NACK back (another RTT/2).
				nackInFlight = true
				nackReadyAt = genMs + ch.profile.BaseRTTMs
			}
			continue
		}

		if needIDR && !isKey {
			// Cannot decode P-frame while reference chain is broken awaiting 1-RTT IDR.
			continue
		}
		if isKey {
			needIDR = false
		}
		delivered[f] = true
		dispTimes[f] = maxArr
	}

	finalizeDeliveryMetrics(&m, frameIntervalMs, genTimes, dispTimes, delivered)
	return m
}

type arrivingShard struct {
	pkt      []byte
	arriveMs float64
}

// Stack 3: QUIC + Static 20% Cauchy FEC (real fec_cauchy.go encode/decode, standard 90 KB IDR + 10 KB P).
func simulateQUICStaticFEC(
	t *testing.T,
	ch *gilbertElliottChannel,
	nFrames int,
	frameIntervalMs float64,
	seed int64,
) wanStackMetrics {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	frameRng := rand.New(rand.NewSource(20261226))
	sizes, isKeys := buildSyntheticFrameSizes(nFrames, false, 1001)

	m := wanStackMetrics{
		StackName:   "3. QUIC + Static 20% FEC",
		FramesTotal: nFrames,
	}
	genTimes := make([]float64, nFrames)
	dispTimes := make([]float64, nFrames)
	delivered := make([]bool, nFrames)

	reasm := NewStripeReassembler()
	staticParityRatio := ParityRatioForChannelLoss(0.20) // 25% parity ratio -> tolerates 20% loss
	needIDR := false
	nackReadyAt := math.Inf(1)
	nackInFlight := false

	for f := range nFrames {
		genMs := float64(f) * frameIntervalMs
		genTimes[f] = genMs

		frameBytes := sizes[f]
		isKey := isKeys[f]
		if nackInFlight && genMs >= nackReadyAt {
			frameBytes = 90 * 1024
			isKey = true
			nackInFlight = false
			nackReadyAt = math.Inf(1)
		}
		if frameBytes > m.PeakFrameBytes {
			m.PeakFrameBytes = frameBytes
		}

		rawFrame := makeRandomV8WireFrame(frameRng, 1, uint32(f+1), isKey, frameBytes)
		m.PayloadBytes += int64(len(rawFrame))

		pkts, err := ChunkUDPFECFrame(rawFrame, 1, uint32(f+1), isKey, staticParityRatio)
		if err != nil {
			t.Fatalf("static FEC ChunkUDPFECFrame failed: %v", err)
		}

		spreadMs := math.Min(7.5, float64(len(pkts))*0.25)
		if len(pkts) <= 2 {
			spreadMs = 0
		}

		arrivals := make([]arrivingShard, 0, len(pkts))
		lostCount := 0
		for i, pkt := range pkts {
			var off float64
			if len(pkts) > 1 && spreadMs > 0 {
				off = spreadMs * float64(i) / float64(len(pkts)-1)
			}
			m.TotalPacketsSent++
			m.WireBytes += int64(len(pkt) - StripeHeaderLen)
			dropped, arr := ch.samplePacket(rng, genMs+off)
			if dropped {
				lostCount++
				m.TotalPacketsLost++
				continue
			}
			arrivals = append(arrivals, arrivingShard{pkt: pkt, arriveMs: arr})
		}

		if lostCount > 0 {
			m.LossAffectedFrames++
		}

		// Feed arriving shards in arrival-time order to capture exact K-th order-statistic completion time.
		sort.Slice(arrivals, func(i, j int) bool { return arrivals[i].arriveMs < arrivals[j].arriveMs })
		var recovered []byte
		var doneAt float64
		for _, a := range arrivals {
			out, _, done, err := reasm.Ingest(a.pkt)
			if err != nil {
				t.Fatalf("static FEC reasm.Ingest frame %d: %v", f+1, err)
			}
			if done {
				recovered = out
				doneAt = a.arriveMs
				break
			}
		}

		if recovered == nil {
			needIDR = true
			if !nackInFlight {
				nackInFlight = true
				nackReadyAt = genMs + ch.profile.BaseRTTMs
			}
			continue
		}
		if !bytes.Equal(recovered, rawFrame) {
			t.Fatalf("static FEC frame %d bit-exact mismatch", f+1)
		}
		if lostCount > 0 {
			m.FECRecoveredFrames++
		}

		if needIDR && !isKey {
			continue
		}
		if isKey {
			needIDR = false
		}
		delivered[f] = true
		dispTimes[f] = doneAt
	}

	finalizeDeliveryMetrics(&m, frameIntervalMs, genTimes, dispTimes, delivered)
	return m
}

type pendingFeedback struct {
	deliverAtMs float64
	fb          FECFeedback
}

// Stack 4: QUIC + Adaptive Burst-Aware Blood Cauchy FEC + Interleaving + Periodic Intra-Refresh/LTR.
func simulateQUICAdaptiveFECIntraRefresh(
	t *testing.T,
	ch *gilbertElliottChannel,
	nFrames int,
	frameIntervalMs float64,
	seed int64,
) (wanStackMetrics, AdaptiveFECStats) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	frameRng := rand.New(rand.NewSource(20261226))
	sizes, isKeys := buildSyntheticFrameSizes(nFrames, true, 1001)

	m := wanStackMetrics{
		StackName:   "4. QUIC + AdaptFEC + IR",
		FramesTotal: nFrames,
	}
	genTimes := make([]float64, nFrames)
	dispTimes := make([]float64, nFrames)
	delivered := make([]bool, nFrames)

	ctrl := NewAdaptiveFECController(AdaptiveFECConfig{})
	reasm := NewStripeReassembler()
	frameIntervalDur := time.Duration(frameIntervalMs * float64(time.Millisecond))

	var fbQueue []pendingFeedback
	var prevDispTime float64
	hasPrevDisp := false

	for f := range nFrames {
		genMs := float64(f) * frameIntervalMs
		genTimes[f] = genMs

		// Deliver any returning ACK/NACK feedback whose return path (RTT/2) reached the host by genMs.
		keep := fbQueue[:0]
		for _, item := range fbQueue {
			if item.deliverAtMs <= genMs {
				ctrl.RecordFeedback(item.fb)
			} else {
				keep = append(keep, item)
			}
		}
		fbQueue = keep

		frameBytes := sizes[f]
		if frameBytes > m.PeakFrameBytes {
			m.PeakFrameBytes = frameBytes
		}

		class := FECFrameIntraRefresh
		if isKeys[f] {
			class = FECFrameIDR
		}
		rawFrame := makeRandomV8WireFrame(frameRng, 1, uint32(f+1), isKeys[f], frameBytes)
		m.PayloadBytes += int64(len(rawFrame))

		pkts, plan, err := ctrl.EncodeFrame(rawFrame, 1, uint32(f+1), class)
		if err != nil {
			t.Fatalf("adaptive FEC EncodeFrame frame %d failed: %v", f+1, err)
		}

		fadeHintMs := 0.0
		if plan.Regime == FECRegimeBursty {
			fadeHintMs = 15.0
		}
		sched := PlanShardSchedule(pkts, frameIntervalDur, fadeHintMs)

		arrivals := make([]arrivingShard, 0, len(sched))
		outcomes := make([]bool, len(sched))
		lostCount := 0
		maxBurst := 0
		curBurst := 0
		maxSampledArr := genMs + ch.profile.BaseRTTMs*0.5

		for i, entry := range sched {
			offMs := float64(entry.Offset) / float64(time.Millisecond)
			m.TotalPacketsSent++
			m.WireBytes += int64(len(entry.Packet) - StripeHeaderLen)

			dropped, arr := ch.samplePacket(rng, genMs+offMs)
			if dropped {
				outcomes[i] = true
				lostCount++
				curBurst++
				if curBurst > maxBurst {
					maxBurst = curBurst
				}
				m.TotalPacketsLost++
				continue
			}
			curBurst = 0
			arrivals = append(arrivals, arrivingShard{pkt: entry.Packet, arriveMs: arr})
			if arr > maxSampledArr {
				maxSampledArr = arr
			}
		}

		if lostCount > 0 {
			m.LossAffectedFrames++
		}

		// Reassemble in real arrival order: Cauchy MDS completes on the K-th fastest shard!
		sort.Slice(arrivals, func(i, j int) bool { return arrivals[i].arriveMs < arrivals[j].arriveMs })
		var recovered []byte
		var doneAt float64
		for _, a := range arrivals {
			out, _, done, err := reasm.Ingest(a.pkt)
			if err != nil {
				t.Fatalf("adaptive FEC reasm.Ingest frame %d: %v", f+1, err)
			}
			if done {
				recovered = out
				doneAt = a.arriveMs
				break
			}
		}

		// Queue returning ACK/NACK feedback to reach host after return one-way delay (RTT/2).
		feedbackBase := maxSampledArr
		if recovered != nil {
			feedbackBase = doneAt
		}
		obsRTT := ch.profile.BaseRTTMs
		if recovered != nil {
			obsRTT = math.Max(2.0, (doneAt-genMs)*2.0)
		}
		fbQueue = append(fbQueue, pendingFeedback{
			deliverAtMs: feedbackBase + ch.profile.BaseRTTMs*0.5,
			fb: FECFeedback{
				FrameID:    uint32(f + 1),
				ShardsSent: len(sched),
				ShardsLost: lostCount,
				MaxBurst:   maxBurst,
				Outcomes:   outcomes,
				RTTMs:      obsRTT,
			},
		})

		if recovered == nil {
			// Unrecoverable loss past FEC capacity: Periodic Intra-Refresh + LTR keeps decoding
			// subsequent frames immediately (no 90 KB IDR bomb, no 1-RTT freeze wall).
			continue
		}
		if !bytes.Equal(recovered, rawFrame) {
			t.Fatalf("adaptive FEC frame %d bit-exact mismatch", f+1)
		}
		if lostCount > 0 {
			m.FECRecoveredFrames++
		}
		// Maintain monotonic display order (drop stale out-of-order frames).
		if hasPrevDisp && doneAt < prevDispTime {
			doneAt = prevDispTime
		}
		prevDispTime = doneAt
		hasPrevDisp = true
		delivered[f] = true
		dispTimes[f] = doneAt
	}

	finalizeDeliveryMetrics(&m, frameIntervalMs, genTimes, dispTimes, delivered)
	return m, ctrl.Stats()
}

func TestWANSim_AdaptiveFECControllerPolicyAndInterleaving(t *testing.T) {
	ctrl := NewAdaptiveFECController(AdaptiveFECConfig{})

	// 1. Clean link (0% loss): M = 0 on normal/intra-refresh P-frames, M = 1 on IDR/paintover.
	if k, m := ctrl.ComputeShards(10, FECFrameNormal); k != 10 || m != 0 {
		t.Fatalf("clean normal P-frame: got (K=%d, M=%d), want (10, 0)", k, m)
	}
	if k, m := ctrl.ComputeShards(15, FECFrameIntraRefresh); k != 15 || m != 0 {
		t.Fatalf("clean intra-refresh frame: got (K=%d, M=%d), want (15, 0)", k, m)
	}
	if k, m := ctrl.ComputeShards(10, FECFrameIDR); k != 10 || m != 1 {
		t.Fatalf("clean IDR frame: got (K=%d, M=%d), want (10, 1)", k, m)
	}
	if k, m := ctrl.ComputeShards(10, FECFramePaintover); k != 10 || m != 1 {
		t.Fatalf("clean paintover frame: got (K=%d, M=%d), want (10, 1)", k, m)
	}

	// Verify literal 0% parity overhead encoding on clean normal P-frames.
	rng := rand.New(rand.NewSource(42))
	rawP := makeRandomV8WireFrame(rng, 1, 1, false, 10*1024)
	pktsClean, planClean, err := ctrl.EncodeFrame(rawP, 1, 1, FECFrameNormal)
	if err != nil {
		t.Fatalf("EncodeFrame clean failed: %v", err)
	}
	if planClean.ParityShards != 0 || planClean.OverheadRatio != 0 || len(pktsClean) != planClean.DataShards {
		t.Fatalf("expected 0%% parity overhead on clean P-frame, got plan=%+v pkts=%d", planClean, len(pktsClean))
	}
	// Verify M=0 shards still reassemble bit-exactly via StripeReassembler.
	reasm := NewStripeReassembler()
	var got []byte
	for _, p := range pktsClean {
		out, _, done, err := reasm.Ingest(p)
		if err != nil {
			t.Fatalf("Ingest M=0 shard failed: %v", err)
		}
		if done {
			got = out
		}
	}
	if !bytes.Equal(got, rawP) {
		t.Fatal("M=0 clean frame failed bit-exact reassembly")
	}

	// 2. Mild random loss (2% isolated single drops, burst < 2): M = max(1, ceil(K * 0.15)).
	ctrlMild := NewAdaptiveFECController(AdaptiveFECConfig{})
	// 1 isolated drop out of 50 shards -> 2.0% loss, maxBurst = 1.
	ctrlMild.RecordNack(1, 50, 1, 1, 40.0)
	if st := ctrlMild.Stats(); st.Regime != FECRegimeMild {
		t.Fatalf("2%% isolated loss regime = %s, want mild", st.Regime)
	}
	for _, tc := range []struct{ k, wantM int }{{1, 1}, {6, 1}, {10, 2}, {20, 3}} {
		if _, gotM := ctrlMild.ComputeShards(tc.k, FECFrameNormal); gotM != tc.wantM {
			t.Fatalf("mild loss K=%d: got M=%d, want %d", tc.k, gotM, tc.wantM)
		}
	}

	// 3. Bursty Wi-Fi loss: fast 1-frame attack sets M = max(B+1, ceil(K * lossRate * 2.0)), capped at K.
	ctrlBurst := NewAdaptiveFECController(AdaptiveFECConfig{})
	// Single frame hits a 4-packet consecutive Wi-Fi burst out of 16 shards (25% loss, B=4).
	ctrlBurst.RecordNack(1, 16, 4, 4, 85.0)
	if st := ctrlBurst.Stats(); st.Regime != FECRegimeBursty || st.MaxObservedBurst != 4 {
		t.Fatalf("1-frame burst attack failed: %+v", st)
	}
	// For K=10: max(4+1, ceil(10*0.25*2)) = max(5, 5) = 5.
	if _, gotM := ctrlBurst.ComputeShards(10, FECFrameNormal); gotM != 5 {
		t.Fatalf("bursty K=10 (B=4, loss=25%%): got M=%d, want 5", gotM)
	}
	// For K=15: max(4+1, ceil(15*0.25*2)) = max(5, 8) = 8.
	if _, gotM := ctrlBurst.ComputeShards(15, FECFrameNormal); gotM != 8 {
		t.Fatalf("bursty K=15 (B=4, loss=25%%): got M=%d, want 8", gotM)
	}
	// Extreme burst (B=12 on K=10): capped at K=10 (50% recovery, K+M=20 <= 32).
	ctrlBurst.RecordNack(2, 16, 12, 12, 110.0)
	if _, gotM := ctrlBurst.ComputeShards(10, FECFrameNormal); gotM != 10 {
		t.Fatalf("extreme burst cap K=10: got M=%d, want 10 (50%% recovery cap)", gotM)
	}

	// 4. Slow exponential decay across 30 clean frames.
	for i := range 10 {
		ctrlBurst.RecordAck(uint32(10+i), 16, 42.0)
	}
	if _, midM := ctrlBurst.ComputeShards(15, FECFrameNormal); midM < 4 {
		t.Fatalf("after only 10 clean frames protection decayed too fast: M=%d, want >= 4", midM)
	}
	for i := range 20 {
		ctrlBurst.RecordAck(uint32(20+i), 16, 40.0)
	}
	if st := ctrlBurst.Stats(); st.Regime != FECRegimeClean || st.CleanStreak != 30 {
		t.Fatalf("after 30 clean frames expected clean regime: %+v", st)
	}
	if _, cleanM := ctrlBurst.ComputeShards(15, FECFrameNormal); cleanM != 0 {
		t.Fatalf("after 30 clean frames expected M=0 on normal P-frame, got %d", cleanM)
	}

	// 5. Interleaving spreads multi-block frames across blocks so a 6-packet consecutive fade
	// only hits <= 2 shards per block instead of destroying block 0!
	ctrlInter := NewAdaptiveFECController(AdaptiveFECConfig{})
	ctrlInter.RecordNack(1, 16, 3, 3, 50.0)
	rawBig := makeRandomV8WireFrame(rng, 2, 5, true, 64*1024)
	seqPkts, bigPlan, err := ctrlInter.EncodeFrame(rawBig, 2, 5, FECFrameIDR)
	if err != nil {
		t.Fatalf("EncodeFrame big IDR failed: %v", err)
	}
	if bigPlan.BlockCount < 3 {
		t.Fatalf("expected multi-block (>=3) for 64KB frame, got %d", bigPlan.BlockCount)
	}
	interPkts := InterleaveShards(seqPkts)
	if len(interPkts) != len(seqPkts) {
		t.Fatalf("InterleaveShards changed packet count: %d vs %d", len(interPkts), len(seqPkts))
	}
	// Drop a 6-packet consecutive burst starting at index 3 of the interleaved stream.
	surviving := append([][]byte(nil), interPkts[:3]...)
	surviving = append(surviving, interPkts[9:]...)
	reasmInter := NewStripeReassembler()
	var recBig []byte
	for _, p := range surviving {
		out, _, done, err := reasmInter.Ingest(p)
		if err != nil {
			t.Fatalf("interleaved Ingest failed: %v", err)
		}
		if done {
			recBig = out
		}
	}
	if !bytes.Equal(recBig, rawBig) {
		t.Fatal("interleaved 64KB frame failed to recover from 6-packet consecutive burst!")
	}

	// Verify PlanShardSchedule bounds spread <= frameInterval * 0.45 (7.5ms at 60fps).
	frameDur := time.Second / 60
	sched := PlanShardSchedule(seqPkts, frameDur, 15.0)
	if len(sched) != len(seqPkts) {
		t.Fatalf("schedule len = %d, want %d", len(sched), len(seqPkts))
	}
	maxAllowed := time.Duration(float64(frameDur) * PacerDefaultFrameFraction)
	if lastOff := sched[len(sched)-1].Offset; lastOff > maxAllowed || lastOff <= 0 {
		t.Fatalf("schedule spread = %v, want in (0, %v]", lastOff, maxAllowed)
	}

	// 6. Concurrency safety under -race.
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := range 50 {
				if step%7 == 0 {
					ctrl.RecordNack(uint32(id*100+step), 15, 3, 2, 65.0)
				} else {
					ctrl.RecordAck(uint32(id*100+step), 15, 42.0)
				}
				_, _ = ctrl.ComputeShards(12, FECFrameIntraRefresh)
				_ = ctrl.Stats()
			}
		}(g)
	}
	wg.Wait()
}

func TestWANSim_H264IntraRefreshAndLTRRecovery(t *testing.T) {
	clangPath, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("clang not found on PATH")
	}
	pkgCfgPath, err := exec.LookPath("pkg-config")
	if err != nil {
		t.Skip("pkg-config not found on PATH")
	}
	cflagsRaw, err := exec.Command(pkgCfgPath, "--cflags", "x264").Output()
	if err != nil {
		t.Skip("libx264 pkg-config not available")
	}
	libsRaw, err := exec.Command(pkgCfgPath, "--libs", "x264").Output()
	if err != nil {
		t.Skip("libx264 pkg-config libs not available")
	}

	binPath := filepath.Join(t.TempDir(), "v8_ir_ltr_probe")
	args := []string{
		"-O3", "-std=c11", "-Wall", "-Wextra", "-Werror",
		"-DV8_NO_X11", "-DV8_SELFTEST_MAIN",
	}
	args = append(args, strings.Fields(string(cflagsRaw))...)
	args = append(args, "v8_engine.c")
	args = append(args, strings.Fields(string(libsRaw))...)
	args = append(args, "-lm", "-o", binPath)

	compileOut, err := exec.Command(clangPath, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("clang compile v8_engine.c failed: %v\n%s", err, string(compileOut))
	}

	runOut, err := exec.Command(binPath).CombinedOutput()
	if err != nil {
		t.Fatalf("v8_ir_ltr_probe failed: %v\n%s", err, string(runOut))
	}
	outStr := string(runOut)
	if !strings.Contains(outStr, "INTRA_REFRESH_PEAK_BENCH:") {
		t.Fatalf("missing INTRA_REFRESH_PEAK_BENCH output:\n%s", outStr)
	}

	// Parse peak_reduction and recovery_frame_reduction to enforce real regression guardrails.
	var peakRed, recRed float64
	for _, line := range strings.Split(outStr, "\n") {
		if !strings.Contains(line, "INTRA_REFRESH_PEAK_BENCH:") {
			continue
		}
		t.Log(line)
		for _, tok := range strings.Fields(line) {
			if strings.HasPrefix(tok, "peak_reduction=") {
				v := strings.TrimSuffix(strings.TrimPrefix(tok, "peak_reduction="), "%")
				peakRed, _ = strconv.ParseFloat(v, 64)
			}
			if strings.HasPrefix(tok, "recovery_frame_reduction=") {
				v := strings.TrimSuffix(strings.TrimPrefix(tok, "recovery_frame_reduction="), "%")
				recRed, _ = strconv.ParseFloat(v, 64)
			}
		}
	}
	if peakRed < 55.0 || recRed < 75.0 {
		t.Fatalf("expected strong peak/recovery frame-size reduction from Intra-Refresh, got peak=%.1f%% recovery=%.1f%%\n%s",
			peakRed, recRed, outStr)
	}
}

func TestWANSim_RealLoopbackQUICAdaptiveFEC(t *testing.T) {
	// Exercise real HTTP/3 WebTransport QUIC datagrams + AdaptiveFECController + InterleaveShards
	// + StripeReassembler under a real Gilbert-Elliott bursty Wi-Fi channel filter on loopback.
	host := newMockV8Host()
	srv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr: "127.0.0.1:0",
		Host:       host,
		PacerConfig: PacerConfig{
			FPS:          60,
			TargetSpread: 3 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = srv.Close() }()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18774/wt-cert-hash", nil)
	req.Host = "127.0.0.1:18774"
	srv.HandleCertHash(rec, req)
	var certResp WebTransportCertHashResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &certResp); err != nil {
		t.Fatalf("parse /wt-cert-hash: %v", err)
	}

	dialer, clientSess := dialV8WebTransportWithPinnedHash(t, certResp.URL, certResp.Hash)
	defer dialer.Close()

	ctrlCtx, ctrlCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ctrlCancel()
	ctrlStream, err := clientSess.AcceptStream(ctrlCtx)
	if err != nil {
		_ = clientSess.CloseWithError(0, "accept failed")
		t.Fatalf("AcceptStream failed: %v", err)
	}
	defer func() {
		_ = ctrlStream.Close()
		_ = clientSess.CloseWithError(0, "done")
		deadline := time.Now().Add(2 * time.Second)
		for srv.SessionCount() > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}()
	helloLine, err := bufio.NewReader(ctrlStream).ReadBytes('\n')
	if err != nil {
		t.Fatalf("read hello failed: %v", err)
	}
	var hello WebTransportV8HelloMessage
	if err := json.Unmarshal(bytes.TrimSpace(helloLine), &hello); err != nil {
		t.Fatalf("unmarshal hello: %v", err)
	}
	serverSess, ok := srv.Session(hello.ClientID)
	if !ok {
		t.Fatalf("server session %d not found", hello.ClientID)
	}

	// Send 30 real 14 KB Intra-Refresh 0x06 frames encoded by AdaptiveFECController directly over
	// live QUIC datagrams while injecting a real Gilbert-Elliott bursty drop filter on receive.
	const totalFrames = 30
	adaptive := NewAdaptiveFECController(AdaptiveFECConfig{})
	// Seed one observed burst of length 3 (as happens after first fade on Wi-Fi).
	adaptive.RecordNack(0, 15, 3, 3, 80.0)

	frameRng := rand.New(rand.NewSource(777))
	lossRng := rand.New(rand.NewSource(888))
	ge := newGilbertElliottChannel(gilbertElliottProfile{
		Name:        "10% Bursty Wi-Fi Loopback",
		BaseRTTMs:   80,
		JitterMax:   25,
		JitterStd:   5,
		BadJitterSD: 10,
		PGood:       0.001,
		PBad:        0.35,
		MeanGoodMs:  38,
		MeanBadMs:   15,
	}, 2000, 999)

	rawFrames := make([][]byte, totalFrames)
	sentByFrame := make([]int, totalFrames)

	for i := range totalFrames {
		fid := uint32(i + 1)
		raw := makeRandomV8WireFrame(frameRng, 1, fid, i == 0, 14*1024)
		rawFrames[i] = raw
		class := FECFrameIntraRefresh
		if i == 0 {
			class = FECFrameIDR
		}
		pkts, _, err := adaptive.EncodeFrameInterleaved(raw, 1, fid, class)
		if err != nil {
			t.Fatalf("EncodeFrameInterleaved frame %d: %v", fid, err)
		}
		sentByFrame[i] = len(pkts)

		// Send shards synchronously over live QUIC datagrams and receive them in-flight with burst filter.
		for _, pkt := range pkts {
			if err := serverSess.wtSess.SendDatagram(pkt); err != nil {
				t.Fatalf("QUIC SendDatagram frame %d: %v", fid, err)
			}
		}

		// Collect all datagrams for this frame on client side and apply Gilbert-Elliott drop filter.
		reasm := NewStripeReassembler()
		recvCtx, recvCancel := context.WithTimeout(context.Background(), 3*time.Second)
		outcomes := make([]bool, len(pkts))
		gotCount := 0
		var recovered []byte
		for gotCount < len(pkts) {
			dg, err := clientSess.ReceiveDatagram(recvCtx)
			if err != nil {
				recvCancel()
				t.Fatalf("ReceiveDatagram frame %d (%d/%d): %v", fid, gotCount, len(pkts), err)
			}
			tMs := float64(i)*16.667 + float64(gotCount)*0.35
			dropped, _ := ge.samplePacket(lossRng, tMs)
			outcomes[gotCount] = dropped
			gotCount++
			if dropped {
				continue
			}
			out, _, done, err := reasm.Ingest(dg)
			if err != nil {
				recvCancel()
				t.Fatalf("reasm.Ingest frame %d: %v", fid, err)
			}
			if done && recovered == nil {
				recovered = out
			}
		}
		recvCancel()

		adaptive.RecordPacketOutcomes(fid, outcomes, 80.0)
		if recovered != nil && !bytes.Equal(recovered, raw) {
			t.Fatalf("frame %d QUIC loopback bit-exact mismatch!", fid)
		}
	}

	st := adaptive.Stats()
	if st.FramesEncoded != totalFrames || st.TotalDataShards == 0 {
		t.Fatalf("unexpected loopback adaptive FEC stats: %+v", st)
	}
	t.Logf("REAL_QUIC_LOOPBACK_ADAPTIVE_FEC: frames=%d data_shards=%d parity_shards=%d overhead=%.1f%% eff_loss=%.1f%% max_burst=%d regime=%s",
		st.FramesEncoded, st.TotalDataShards, st.TotalParityShards, st.OverheadPct,
		st.EffectiveLossRate*100, st.MaxObservedBurst, st.Regime)
}

func TestWANSim_FourStackHeadToHeadBenchmark(t *testing.T) {
	const (
		nFrames         = 300 // 5 seconds @ 60 fps
		frameIntervalMs = 1000.0 / 60.0
		durationMs      = float64(nFrames) * frameIntervalMs
	)

	rttConfigs := []struct {
		Label     string
		BaseRTTMs float64
	}{
		{Label: "WAN-80ms-RTT", BaseRTTMs: 80.0},
		{Label: "CrossOcean-385ms-RTT", BaseRTTMs: 385.0},
	}

	var report strings.Builder
	fmt.Fprintf(&report, "\n========================================================================================================================================\n")
	fmt.Fprintf(&report, "PULSE v8 HOSTILE WAN SIMULATOR — 4-STACK HEAD-TO-HEAD BENCHMARK (300 frames = 5s @ 60fps, ±25ms Wi-Fi jitter, Gilbert-Elliott Markov, shared <=16ms dejitter pacer)\n")
	fmt.Fprintf(&report, "========================================================================================================================================\n")

	for rIdx, rc := range rttConfigs {
		profiles := []gilbertElliottProfile{
			{
				Name:        "0% Clean",
				BaseRTTMs:   rc.BaseRTTMs,
				JitterMax:   25.0,
				JitterStd:   2.5,
				BadJitterSD: 2.5,
				PGood:       0.0,
				PBad:        0.0,
				MeanGoodMs:  0,
				MeanBadMs:   0,
			},
			{
				Name:        "5% Random",
				BaseRTTMs:   rc.BaseRTTMs,
				JitterMax:   25.0,
				JitterStd:   4.5,
				BadJitterSD: 4.5,
				PGood:       0.05,
				PBad:        0.05,
				MeanGoodMs:  0,
				MeanBadMs:   0,
			},
			{
				Name:        "10% Bursty Wi-Fi",
				BaseRTTMs:   rc.BaseRTTMs,
				JitterMax:   25.0,
				JitterStd:   5.0,
				BadJitterSD: 10.0,
				PGood:       0.001,
				PBad:        0.35,
				MeanGoodMs:  38.0,
				MeanBadMs:   15.0,
			},
			{
				Name:        "20% Extreme Bursty",
				BaseRTTMs:   rc.BaseRTTMs,
				JitterMax:   25.0,
				JitterStd:   5.5,
				BadJitterSD: 11.0,
				PGood:       0.002,
				PBad:        0.45,
				MeanGoodMs:  25.5,
				MeanBadMs:   20.0,
			},
		}

		fmt.Fprintf(&report, "\n--- %s (Base RTT %.0f ms, One-Way %.1f ms, ±25 ms Wi-Fi Jitter) ---\n",
			rc.Label, rc.BaseRTTMs, rc.BaseRTTMs/2.0)
		fmt.Fprintf(&report, "%-19s | %-24s | %6s | %6s | %6s | %7s | %7s | %7s | %7s | %6s | %8s | %7s | %7s\n",
			"Loss Profile", "Transport Stack", "Loss%", "Ovhd%", "Deliv%", "Recov%", "p50 ms", "p95 ms", "p99 ms", "Jit ms", "MaxFrz", "Frz>100", "PeakKB")
		fmt.Fprintf(&report, "--------------------+--------------------------+--------+--------+--------+---------+---------+---------+---------+--------+----------+---------+--------\n")

		for pIdx, prof := range profiles {
			chSeed := int64(202600 + rIdx*100 + pIdx*17)
			ch := newGilbertElliottChannel(prof, durationMs, chSeed)

			mTCP := simulateRawTCP(ch, nFrames, frameIntervalMs, chSeed+1)
			mUnrel := simulateQUICUnreliableNoFEC(ch, nFrames, frameIntervalMs, chSeed+2)
			mStatic := simulateQUICStaticFEC(t, ch, nFrames, frameIntervalMs, chSeed+3)
			mAdapt, _ := simulateQUICAdaptiveFECIntraRefresh(t, ch, nFrames, frameIntervalMs, chSeed+4)

			stacks := []wanStackMetrics{mTCP, mUnrel, mStatic, mAdapt}
			for _, s := range stacks {
				recStr := "  n/a "
				if s.StackName[0] == '3' || s.StackName[0] == '4' {
					recStr = fmt.Sprintf("%6.1f%%", s.FECRecoveryPct())
				}
				fmt.Fprintf(&report, "%-19s | %-24s | %5.1f%% | %5.1f%% | %5.1f%% | %7s | %7.1f | %7.1f | %7.1f | %6.2f | %6.1fms | %7d | %5.1fKB\n",
					prof.Name,
					s.StackName,
					s.PacketLossPct(),
					s.OverheadPct(),
					s.DeliveredPct(),
					recStr,
					s.P50LatencyMs,
					s.P95LatencyMs,
					s.P99LatencyMs,
					s.JitterMs,
					s.MaxFreezeMs,
					s.FreezesOver100Ms,
					float64(s.PeakFrameBytes)/1024.0,
				)
			}
			fmt.Fprintf(&report, "--------------------+--------------------------+--------+--------+--------+---------+---------+---------+---------+--------+----------+---------+--------\n")

			// Hard assertions proving core resilience & overhead invariants on every RTT profile:
			switch prof.Name {
			case "0% Clean":
				if mAdapt.OverheadPct() > 3.0 {
					t.Errorf("[%s / %s] Adaptive FEC clean overhead = %.2f%%, want <= 3.0%%", rc.Label, prof.Name, mAdapt.OverheadPct())
				}
				if mStatic.OverheadPct() < 20.0 {
					t.Errorf("[%s / %s] Static 20%% FEC clean overhead = %.2f%%, expected >= 20%% waste", rc.Label, prof.Name, mStatic.OverheadPct())
				}
				if mAdapt.FreezesOver100Ms != 0 || mAdapt.JitterMs >= 5.0 {
					t.Errorf("[%s / %s] Adaptive FEC clean freezes=%d jitter=%.2fms, want 0 freezes and <5ms jitter",
						rc.Label, prof.Name, mAdapt.FreezesOver100Ms, mAdapt.JitterMs)
				}
			case "5% Random":
				if mAdapt.FreezesOver100Ms != 0 {
					t.Errorf("[%s / %s] Adaptive FEC freezes>100ms = %d, want 0", rc.Label, prof.Name, mAdapt.FreezesOver100Ms)
				}
				if mAdapt.JitterMs >= 5.0 {
					t.Errorf("[%s / %s] Adaptive FEC jitter = %.2fms, want < 5.0ms", rc.Label, prof.Name, mAdapt.JitterMs)
				}
				if mAdapt.P99LatencyMs >= mTCP.P99LatencyMs {
					t.Errorf("[%s / %s] Adaptive FEC p99=%.1fms should beat TCP p99=%.1fms", rc.Label, prof.Name, mAdapt.P99LatencyMs, mTCP.P99LatencyMs)
				}
			case "10% Bursty Wi-Fi":
				if mAdapt.FreezesOver100Ms != 0 {
					t.Errorf("[%s / %s] Adaptive FEC freezes>100ms = %d, want 0", rc.Label, prof.Name, mAdapt.FreezesOver100Ms)
				}
				if mAdapt.JitterMs >= 5.0 {
					t.Errorf("[%s / %s] Adaptive FEC jitter = %.2fms, want < 5.0ms", rc.Label, prof.Name, mAdapt.JitterMs)
				}
				if mAdapt.FECRecoveryPct() <= mStatic.FECRecoveryPct() {
					t.Errorf("[%s / %s] Adaptive FEC burst recovery %.1f%% should beat Static 20%% FEC %.1f%%",
						rc.Label, prof.Name, mAdapt.FECRecoveryPct(), mStatic.FECRecoveryPct())
				}
				if mAdapt.P95LatencyMs >= mTCP.P95LatencyMs {
					t.Errorf("[%s / %s] Adaptive FEC p95=%.1fms should drastically beat TCP p95=%.1fms",
						rc.Label, prof.Name, mAdapt.P95LatencyMs, mTCP.P95LatencyMs)
				}
			case "20% Extreme Bursty":
				if mAdapt.FreezesOver100Ms != 0 {
					t.Errorf("[%s / %s] Adaptive FEC freezes>100ms = %d, want 0", rc.Label, prof.Name, mAdapt.FreezesOver100Ms)
				}
				if mAdapt.JitterMs >= 5.0 {
					t.Errorf("[%s / %s] Adaptive FEC jitter = %.2fms, want < 5.0ms", rc.Label, prof.Name, mAdapt.JitterMs)
				}
				if mAdapt.FECRecoveryPct() <= mStatic.FECRecoveryPct() {
					t.Errorf("[%s / %s] Adaptive FEC extreme burst recovery %.1f%% should beat Static 20%% FEC %.1f%%",
						rc.Label, prof.Name, mAdapt.FECRecoveryPct(), mStatic.FECRecoveryPct())
				}
			}
		}
	}

	t.Log(report.String())
}

// BenchmarkAdaptiveCauchyFEC_EncodeRecover16KB measures real CPU cost of AdaptiveFECController
// encoding, interleaving, and GF(2^8) Cauchy recovering a 16 KB Intra-Refresh frame under burst loss.
func BenchmarkAdaptiveCauchyFEC_EncodeRecover16KB(b *testing.B) {
	rng := rand.New(rand.NewSource(42))
	raw := makeRandomV8WireFrame(rng, 1, 1, false, 16*1024)
	ctrl := NewAdaptiveFECController(AdaptiveFECConfig{})
	ctrl.RecordNack(1, 15, 4, 4, 80.0) // arm burst protection

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		fid := uint32(i + 1)
		pkts, _, err := ctrl.EncodeFrameInterleaved(raw, 1, fid, FECFrameIntraRefresh)
		if err != nil {
			b.Fatal(err)
		}
		// Simulate 4-packet consecutive Wi-Fi burst drop.
		reasm := NewStripeReassembler()
		for j, p := range pkts {
			if j >= 2 && j < 6 {
				continue
			}
			if _, _, done, err := reasm.Ingest(p); err != nil {
				b.Fatal(err)
			} else if done {
				break
			}
		}
	}
}
