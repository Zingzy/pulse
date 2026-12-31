package main

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	flowMinInflightToGate   = 3
	flowStalledExcludeMs    = 1200.0
	flowStalledResetMs      = 2000.0
	flowCRFQueueHighMs      = 25.0
	flowCRFQueueClearMs     = 12.0
	flowCRFDeltaMax         = float32(8.0)
	flowCRFStepUpInterval   = 250 * time.Millisecond
	flowCRFRecoverHoldoff   = 800 * time.Millisecond
	flowCRFStepDownInterval = 400 * time.Millisecond
)

type inflightFrame struct {
	epoch  uint32
	fid    uint32
	sentAt time.Time
	bytes  int
}

type clientFlowState struct {
	id           uint64
	hasAcked     bool
	paused       bool
	minRttMs     float64
	minRttAt     time.Time
	queueMs      float64
	deliveredBps float64
	inflight     []inflightFrame
	lastAckAt    time.Time
}

type FlowStats struct {
	TrackedClients    int     `json:"tracked_clients"`
	AckedClients      int     `json:"acked_clients"`
	MaxQueueMs        float64 `json:"max_queue_ms"`
	MinRttMs          float64 `json:"min_rtt_ms"`
	MaxInflight       int     `json:"max_inflight"`
	GatePauses        uint64  `json:"gate_pauses"`
	StalledResets     uint64  `json:"stalled_resets"`
	EffectiveCRFDelta float32 `json:"effective_crf_delta"`
	CongestionEvents  uint64  `json:"congestion_events"`
}

// FlowController implements voxl-style ACK-gated capture (`FlowOK`) + delay-target
// adaptive CRF delta steering (`EffectiveCRFDelta`, 0..+8) so a standing router/Wi-Fi
// queue never builds up.
type FlowController struct {
	mu               sync.Mutex
	clients          map[uint64]*clientFlowState
	gatePauses       uint64
	stalledResets    uint64
	congestionEvents uint64
	crfDelta         float32
	lastCrfUpAt      time.Time
	lastCrfDownAt    time.Time
}

func NewFlowController() *FlowController {
	return &FlowController{
		clients: make(map[uint64]*clientFlowState),
	}
}

func (fc *FlowController) RemoveClient(clientID uint64) {
	if fc == nil || clientID == 0 {
		return
	}
	fc.mu.Lock()
	delete(fc.clients, clientID)
	fc.mu.Unlock()
}

// SetClientPaused marks a viewer (e.g. a hidden background tab) as explicitly paused so
// its flow-control slot neither gates capture nor raises CRF for active viewers.
func (fc *FlowController) SetClientPaused(clientID uint64, paused bool) {
	if fc == nil || clientID == 0 {
		return
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	cs := fc.clients[clientID]
	if cs == nil {
		if !paused {
			return
		}
		cs = &clientFlowState{id: clientID}
		fc.clients[clientID] = cs
	}
	cs.paused = paused
	if paused {
		cs.inflight = cs.inflight[:0]
		cs.queueMs = 0
	}
}

func (fc *FlowController) hasHealthyOtherClientLocked(excludeID uint64, now time.Time) bool {
	for id, other := range fc.clients {
		if id == excludeID || !other.hasAcked || other.paused || other.lastAckAt.IsZero() {
			continue
		}
		ackAgeMs := float64(now.Sub(other.lastAckAt).Microseconds()) / 1000.0
		if ackAgeMs >= 0 && ackAgeMs <= flowStalledExcludeMs {
			return true
		}
	}
	return false
}

func (fc *FlowController) isExcludedClientLocked(cs *clientFlowState, now time.Time) bool {
	if cs.paused {
		return true
	}
	if !cs.hasAcked || cs.lastAckAt.IsZero() {
		return false
	}
	ackAgeMs := float64(now.Sub(cs.lastAckAt).Microseconds()) / 1000.0
	return ackAgeMs > flowStalledExcludeMs && fc.hasHealthyOtherClientLocked(cs.id, now)
}

func (fc *FlowController) OnFrameSent(clientID uint64, epoch, fid uint32, nBytes int, now time.Time) {
	if fc == nil || clientID == 0 {
		return
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	cs := fc.clients[clientID]
	if cs == nil {
		cs = &clientFlowState{id: clientID}
		fc.clients[clientID] = cs
	}
	if cs.paused {
		return
	}
	if len(cs.inflight) > 0 && cs.inflight[len(cs.inflight)-1].epoch != epoch {
		cs.inflight = cs.inflight[:0]
	}
	cs.inflight = append(cs.inflight, inflightFrame{
		epoch:  epoch,
		fid:    fid,
		sentAt: now,
		bytes:  nBytes,
	})
	if len(cs.inflight) > 96 {
		cs.inflight = cs.inflight[len(cs.inflight)-96:]
	}
}

func (fc *FlowController) OnFrameAck(clientID uint64, epoch, fid uint32, now time.Time) {
	if fc == nil || clientID == 0 {
		return
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	cs := fc.clients[clientID]
	if cs == nil {
		cs = &clientFlowState{id: clientID}
		fc.clients[clientID] = cs
	}
	cs.hasAcked = true
	cs.lastAckAt = now

	ackedBytes := 0
	var matchedSent time.Time
	keep := cs.inflight[:0]
	for _, f := range cs.inflight {
		if f.epoch == epoch && f.fid <= fid {
			ackedBytes += f.bytes
			if f.fid == fid || matchedSent.IsZero() {
				matchedSent = f.sentAt
			}
			continue
		}
		if f.epoch != epoch && epoch > f.epoch {
			continue
		}
		keep = append(keep, f)
	}
	cs.inflight = keep

	if !matchedSent.IsZero() {
		rttMs := float64(now.Sub(matchedSent).Microseconds()) / 1000.0
		if rttMs < 0.5 {
			rttMs = 0.5
		}
		if cs.minRttMs == 0 || rttMs < cs.minRttMs || now.Sub(cs.minRttAt) > 15*time.Second {
			if cs.minRttMs == 0 || rttMs < cs.minRttMs {
				cs.minRttMs = rttMs
			} else {
				cs.minRttMs = cs.minRttMs*0.8 + rttMs*0.2
			}
			cs.minRttAt = now
		}
		qSample := rttMs - cs.minRttMs
		if qSample < 0 {
			qSample = 0
		}
		if cs.queueMs == 0 {
			cs.queueMs = qSample
		} else {
			cs.queueMs = cs.queueMs*0.7 + qSample*0.3
		}
		if ackedBytes > 0 && rttMs > 0 {
			instBps := float64(ackedBytes*8) / (rttMs / 1000.0)
			if cs.deliveredBps == 0 {
				cs.deliveredBps = instBps
			} else {
				cs.deliveredBps = cs.deliveredBps*0.8 + instBps*0.2
			}
		}
	}
}

// FlowOK returns false when any active ACK-capable viewer has at least 3 inflight frames
// AND a standing network queue above budget (minRtt + 120ms or ceil((minRtt+40)/interval)+2 frames).
// Clients stalled for >2000ms are reset instead of blocking healthy viewers.
func (fc *FlowController) FlowOK(now time.Time, intervalMs float64) bool {
	if fc == nil {
		return true
	}
	if intervalMs <= 1.0 {
		intervalMs = 16.667
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()

	for _, cs := range fc.clients {
		if !cs.hasAcked || cs.paused || len(cs.inflight) == 0 {
			continue
		}
		oldestAgeMs := float64(now.Sub(cs.inflight[0].sentAt).Microseconds()) / 1000.0
		if oldestAgeMs > flowStalledResetMs {
			cs.inflight = cs.inflight[:0]
			cs.queueMs = 0
			fc.stalledResets++
			continue
		}
		if fc.isExcludedClientLocked(cs, now) {
			continue
		}
		if len(cs.inflight) < flowMinInflightToGate {
			continue
		}
		rtt := cs.minRttMs
		if rtt <= 0 {
			rtt = 40.0
		}
		maxN := int(math.Ceil((rtt+40.0)/intervalMs)) + 2
		if maxN < 4 {
			maxN = 4
		} else if maxN > 40 {
			maxN = 40
		}
		maxAgeMs := rtt + 120.0
		if len(cs.inflight) >= maxN || oldestAgeMs > maxAgeMs {
			fc.gatePauses++
			return false
		}
	}
	return true
}

// EffectiveCRFDelta returns a smooth congestion CRF offset in [0.0, +8.0]:
// increases when queueing delay exceeds 25ms, and recovers smoothly back to 0
// once queue stays <= 12ms.
func (fc *FlowController) EffectiveCRFDelta(now time.Time) float32 {
	if fc == nil {
		return 0
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()

	congested := false
	severe := false
	clear := true
	hasActiveAcked := false

	for _, cs := range fc.clients {
		if !cs.hasAcked || cs.paused {
			continue
		}
		oldestAgeMs := 0.0
		if len(cs.inflight) > 0 {
			oldestAgeMs = float64(now.Sub(cs.inflight[0].sentAt).Microseconds()) / 1000.0
			if oldestAgeMs > flowStalledResetMs {
				cs.inflight = cs.inflight[:0]
				cs.queueMs = 0
				fc.stalledResets++
				oldestAgeMs = 0
			}
		}
		if fc.isExcludedClientLocked(cs, now) {
			continue
		}
		hasActiveAcked = true
		rtt := cs.minRttMs
		if rtt <= 0 {
			rtt = 40.0
		}
		if cs.queueMs > flowCRFQueueHighMs || (len(cs.inflight) >= flowMinInflightToGate && oldestAgeMs > rtt+75.0) {
			congested = true
			if cs.queueMs > 60.0 || (len(cs.inflight) >= flowMinInflightToGate && oldestAgeMs > rtt+120.0) {
				severe = true
			}
		}
		if cs.queueMs > flowCRFQueueClearMs || (len(cs.inflight) >= flowMinInflightToGate && oldestAgeMs > rtt+40.0) {
			clear = false
		}
	}

	if !hasActiveAcked {
		if fc.crfDelta > 0 && (fc.lastCrfDownAt.IsZero() || now.Sub(fc.lastCrfDownAt) >= flowCRFStepDownInterval) {
			fc.crfDelta -= 1.0
			if fc.crfDelta < 0 {
				fc.crfDelta = 0
			}
			fc.lastCrfDownAt = now
		}
		return fc.crfDelta
	}

	if congested && (fc.lastCrfUpAt.IsZero() || now.Sub(fc.lastCrfUpAt) >= flowCRFStepUpInterval) {
		step := float32(1.0)
		if severe {
			step = 2.0
		}
		fc.crfDelta += step
		if fc.crfDelta > flowCRFDeltaMax {
			fc.crfDelta = flowCRFDeltaMax
		}
		fc.lastCrfUpAt = now
		fc.congestionEvents++
	} else if !congested && clear && fc.crfDelta > 0 &&
		(fc.lastCrfUpAt.IsZero() || now.Sub(fc.lastCrfUpAt) >= flowCRFRecoverHoldoff) &&
		(fc.lastCrfDownAt.IsZero() || now.Sub(fc.lastCrfDownAt) >= flowCRFStepDownInterval) {
		fc.crfDelta -= 1.0
		if fc.crfDelta < 0 {
			fc.crfDelta = 0
		}
		fc.lastCrfDownAt = now
	}

	return fc.crfDelta
}

func (fc *FlowController) Stats() FlowStats {
	if fc == nil {
		return FlowStats{}
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	st := FlowStats{
		TrackedClients:    len(fc.clients),
		GatePauses:        fc.gatePauses,
		StalledResets:     fc.stalledResets,
		EffectiveCRFDelta: fc.crfDelta,
		CongestionEvents:  fc.congestionEvents,
	}
	for _, cs := range fc.clients {
		if cs.hasAcked {
			st.AckedClients++
			if cs.queueMs > st.MaxQueueMs {
				st.MaxQueueMs = cs.queueMs
			}
			if cs.minRttMs > 0 && (st.MinRttMs == 0 || cs.minRttMs < st.MinRttMs) {
				st.MinRttMs = cs.minRttMs
			}
		}
		if len(cs.inflight) > st.MaxInflight {
			st.MaxInflight = len(cs.inflight)
		}
	}
	return st
}

// ScreenWaitTracker powers voxl-style agent `/wait?idle=300` and `/wait?change&since=N`
// endpoints with zero polling overhead using existing XDamage notifications.
type ScreenWaitTracker struct {
	mu           sync.Mutex
	seq          uint64
	lastChangeAt time.Time
	notifyCh     chan struct{}
}

func NewScreenWaitTracker() *ScreenWaitTracker {
	return &ScreenWaitTracker{
		lastChangeAt: time.Now(),
		notifyCh:     make(chan struct{}),
	}
}

func (w *ScreenWaitTracker) RecordChange(now time.Time) uint64 {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	w.seq++
	seq := w.seq
	w.lastChangeAt = now
	close(w.notifyCh)
	w.notifyCh = make(chan struct{})
	w.mu.Unlock()
	return seq
}

func (w *ScreenWaitTracker) CurrentSeq() uint64 {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seq
}

func (w *ScreenWaitTracker) HandleWait(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Access-Control-Allow-Origin", "*")
	rw.Header().Set("Cache-Control", "no-store")

	q := r.URL.Query()
	wantChange := q.Has("change")
	idleMs := 300
	if v, err := strconv.Atoi(q.Get("idle")); err == nil && v >= 20 && v <= 30000 {
		idleMs = v
	}
	timeoutMs := 10000
	if v, err := strconv.Atoi(q.Get("timeout")); err == nil && v >= 50 && v <= 60000 {
		timeoutMs = v
	}
	var sinceSeq uint64
	hasSince := false
	if s := q.Get("since"); s != "" {
		if v, err := strconv.ParseUint(s, 10, 64); err == nil {
			sinceSeq = v
			hasSince = true
		}
	}

	start := time.Now()
	deadline := start.Add(time.Duration(timeoutMs) * time.Millisecond)

	w.mu.Lock()
	initSeq := w.seq
	if !hasSince {
		sinceSeq = initSeq
	}
	w.mu.Unlock()

	if wantChange {
		for {
			w.mu.Lock()
			curSeq := w.seq
			ch := w.notifyCh
			w.mu.Unlock()
			if curSeq > sinceSeq {
				_ = json.NewEncoder(rw).Encode(map[string]any{
					"changed":   true,
					"timed_out": false,
					"seq":       curSeq,
					"waited_ms": time.Since(start).Milliseconds(),
				})
				return
			}
			rem := time.Until(deadline)
			if rem <= 0 {
				_ = json.NewEncoder(rw).Encode(map[string]any{
					"changed":   false,
					"timed_out": true,
					"seq":       curSeq,
					"waited_ms": time.Since(start).Milliseconds(),
				})
				return
			}
			timer := time.NewTimer(rem)
			select {
			case <-ch:
				timer.Stop()
			case <-timer.C:
			case <-r.Context().Done():
				timer.Stop()
				return
			}
		}
	}

	idleDur := time.Duration(idleMs) * time.Millisecond
	for {
		w.mu.Lock()
		curSeq := w.seq
		lastChg := w.lastChangeAt
		ch := w.notifyCh
		w.mu.Unlock()

		ref := start
		if lastChg.After(ref) {
			ref = lastChg
		}
		quietRem := time.Until(ref.Add(idleDur))
		if quietRem <= 0 {
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"changed":   curSeq > sinceSeq,
				"timed_out": false,
				"seq":       curSeq,
				"waited_ms": time.Since(start).Milliseconds(),
			})
			return
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"changed":   curSeq > sinceSeq,
				"timed_out": true,
				"seq":       curSeq,
				"waited_ms": time.Since(start).Milliseconds(),
			})
			return
		}
		waitFor := quietRem
		if rem < waitFor {
			waitFor = rem
		}
		timer := time.NewTimer(waitFor)
		select {
		case <-ch:
			timer.Stop()
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			return
		}
	}
}
