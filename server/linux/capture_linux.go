//go:build linux && cgo

package main

/*
#cgo CFLAGS: -O3
#cgo pkg-config: x264
#cgo LDFLAGS: -lX11 -lXext -lXdamage -lXfixes -lm
#include <stdlib.h>
#include "v8_engine.h"
*/
import "C"

import (
	"log"
	"runtime"
	"time"
	"unsafe"
)

const pulseNativeCaptureCGO = true

func (b *V8Broadcaster) openEngine() (*C.V8Engine, int, int) {
	b.mu.Lock()
	w, h := b.width, b.height
	b.mu.Unlock()

	intraRefreshC := C.int(0)
	if b.intraRefresh.Load() {
		intraRefreshC = 1
	}

	cDisp := C.CString(b.display)
	cPreset := C.CString(b.preset)
	defer C.free(unsafe.Pointer(cDisp))
	defer C.free(unsafe.Pointer(cPreset))

	eng := C.v8_engine_create_ex(
		cDisp,
		C.int(w),
		C.int(h),
		C.int(b.fps),
		cPreset,
		C.float(b.baseCRF),
		C.int(b.maxKbps),
		intraRefreshC,
	)
	if eng == nil {
		return nil, w, h
	}
	if !b.chroma444.Load() {
		if C.v8_set_chroma_444(eng, 0) != 0 {
			log.Printf("v8-h264: v8_set_chroma_444(0) failed during openEngine; falling back to 4:4:4")
		}
	}

	rw := int(C.v8_engine_width(eng))
	rh := int(C.v8_engine_height(eng))
	resolvedPreset := C.GoString(C.v8_engine_preset(eng))
	resolvedIR := C.v8_engine_intra_refresh(eng) != 0
	resolved444 := C.v8_engine_chroma_444(eng) != 0
	b.mu.Lock()
	b.width = rw
	b.height = rh
	b.mu.Unlock()

	chromaLabel := "4:4:4"
	if !resolved444 {
		chromaLabel = "4:2:0"
	}
	log.Printf(
		"v8-h264: opened MIT-SHM + Multi-Rect XDamage + libx264 High %s (%dx%d@%dfps preset=%s intra_refresh=%v crf=%.1f max=%dkbps vbv=1600kbit)",
		chromaLabel,
		rw,
		rh,
		b.fps,
		resolvedPreset,
		resolvedIR,
		b.baseCRF,
		b.maxKbps,
	)
	return eng, rw, rh
}

func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (b *V8Broadcaster) startClipboardPoller() chan struct{} {
	stopCh := make(chan struct{})
	go func() {
		b.SeedClipboard()
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if b.viewerCount() == 0 {
					continue
				}
				_, _, _ = b.PollClipboard()
			}
		}
	}()
	return stopCh
}

func (b *V8Broadcaster) loop() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	frameInterval := time.Second / time.Duration(b.fps)
	intervalMs := float64(frameInterval.Microseconds()) / 1000.0

	var eng *C.V8Engine
	var engW, engH int
	var curEpoch uint32
	var frameID uint32
	var nextTick time.Time
	var lastCaptureAt time.Time
	var lastMotion time.Time
	var clipStop chan struct{}
	planesValid := false
	paintoverPending := false

	var cRects [C.V8_MAX_DIRTY_RECTS]C.V8Rect

	paceTimer := time.NewTimer(time.Hour)
	stopTimer(paceTimer)
	defer paceTimer.Stop()

	closeEngine := func() {
		if clipStop != nil {
			close(clipStop)
			clipStop = nil
		}
		if eng != nil {
			C.v8_engine_destroy(eng)
			eng = nil
		}
		planesValid = false
		paintoverPending = false
	}
	defer closeEngine()

	for {
		select {
		case <-b.stopCh:
			return
		default:
		}
		if b.viewerCount() == 0 {
			b.idle.Store(true)
			if eng != nil {
				closeEngine()
				log.Printf("v8-h264: 0 viewers, closed SHM + libx264 (0%% CPU)")
			}
			if b.reopenRequested.Swap(false) || b.intraRefreshDirty.Swap(false) || b.chromaDirty.Swap(false) {
				b.epoch.Add(1)
				b.forceIDR.Store(true)
			}
			nextTick = time.Time{}
			lastCaptureAt = time.Time{}
			lastMotion = time.Time{}
			select {
			case <-b.stopCh:
				return
			case <-b.wakeCh:
			case <-time.After(250 * time.Millisecond):
			}
			continue
		}

		if eng != nil && b.reopenRequested.Swap(false) {
			log.Printf("v8-h264: reopening native engine at updated resolution/config")
			closeEngine()
		}

		if eng != nil && b.intraRefreshDirty.Swap(false) {
			wantIR := C.int(0)
			if b.intraRefresh.Load() {
				wantIR = 1
			}
			if C.v8_set_intra_refresh(eng, wantIR) == 0 {
				curEpoch = b.epoch.Add(1)
				frameID = 0
				b.forceIDR.Store(true)
				log.Printf("v8-h264: dynamically updated intra_refresh=%v via v8_set_intra_refresh (epoch=%d)", b.intraRefresh.Load(), curEpoch)
			} else {
				log.Printf("v8-h264: v8_set_intra_refresh failed; reopening native engine")
				closeEngine()
			}
		}

		if eng != nil && b.chromaDirty.Swap(false) {
			want444C := C.int(0)
			if b.chroma444.Load() {
				want444C = 1
			}
			if C.v8_set_chroma_444(eng, want444C) == 0 {
				curEpoch = b.epoch.Add(1)
				frameID = 0
				planesValid = false
				paintoverPending = false
				b.forceIDR.Store(true)
				log.Printf("v8-h264: dynamically updated chroma=%s via v8_set_chroma_444 (epoch=%d)", b.Chroma(), curEpoch)
			} else {
				log.Printf("v8-h264: v8_set_chroma_444 failed; reopening native engine")
				closeEngine()
			}
		}

		if eng == nil {
			b.reopenRequested.Store(false)
			b.intraRefreshDirty.Store(false)
			b.chromaDirty.Store(false)
			eng, engW, engH = b.openEngine()
			if eng == nil {
				log.Printf("v8-h264: failed to open native engine, retrying in 500ms")
				select {
				case <-b.stopCh:
					return
				case <-time.After(500 * time.Millisecond):
				}
				continue
			}
			clipStop = b.startClipboardPoller()
			curEpoch = b.epoch.Add(1)
			frameID = 0
			planesValid = false
			paintoverPending = false
			nextTick = time.Time{}
			lastCaptureAt = time.Time{}
			b.forceIDR.Store(true)
		}

		// Frame pacing with 2.5ms input-woken capture preemption.
		if !nextTick.IsZero() && !b.forceIDR.Load() && !b.ltrRecoveryPending.Load() && !b.reopenRequested.Load() && !b.intraRefreshDirty.Load() && !b.chromaDirty.Load() {
			for {
				rem := time.Until(nextTick)
				if rem <= 0 {
					break
				}
				if b.viewerCount() == 0 || b.forceIDR.Load() || b.ltrRecoveryPending.Load() || b.reopenRequested.Load() || b.intraRefreshDirty.Load() || b.chromaDirty.Load() {
					break
				}
				if b.inputWoke.Swap(false) {
					select {
					case <-b.wakeCh:
					default:
					}
					target := computeInputWakeTarget(time.Now(), lastCaptureAt, nextTick)
					if wait := time.Until(target); wait > 0 {
						paceTimer.Reset(wait)
						select {
						case <-paceTimer.C:
						case <-b.wakeCh:
							stopTimer(paceTimer)
						}
					}
					break
				}
				paceTimer.Reset(rem)
				select {
				case <-paceTimer.C:
				case <-b.wakeCh:
					stopTimer(paceTimer)
					if b.reopenRequested.Load() || b.chromaDirty.Load() {
						goto paced
					}
					if b.inputWoke.Swap(false) {
						target := computeInputWakeTarget(time.Now(), lastCaptureAt, nextTick)
						if wait := time.Until(target); wait > 0 {
							paceTimer.Reset(wait)
							select {
							case <-paceTimer.C:
							case <-b.wakeCh:
								stopTimer(paceTimer)
							}
						}
						goto paced
					}
				}
			}
		}
	paced:
		if b.viewerCount() == 0 || b.reopenRequested.Load() || b.intraRefreshDirty.Load() || b.chromaDirty.Load() {
			continue
		}

		// voxl ACK-gated flow control: pause briefly (~4ms) when any active ACK-capable
		// client has >= 3 inflight frames and exceeds the network queue budget.
		if !b.forceIDR.Load() && !b.ltrRecoveryPending.Load() && !b.reopenRequested.Load() && !b.intraRefreshDirty.Load() && !b.chromaDirty.Load() && b.flowCtl != nil && !b.flowCtl.FlowOK(time.Now(), intervalMs) {
			paceTimer.Reset(4 * time.Millisecond)
			select {
			case <-paceTimer.C:
			case <-b.wakeCh:
				stopTimer(paceTimer)
			}
			continue
		}

		var nRectsC C.int
		var dirtyPctC C.float
		damaged := C.v8_engine_wait_damage_rects(
			eng,
			0,
			&cRects[0],
			C.V8_MAX_DIRTY_RECTS,
			&nRectsC,
			&dirtyPctC,
		) != 0
		if damaged && b.waitTracker != nil {
			b.waitTracker.RecordChange(time.Now())
		}

		wantIDR := b.forceIDR.Swap(false)
		wantRecovery := b.ltrRecoveryPending.Swap(false)
		paintoverDue := paintoverPending && !lastMotion.IsZero() && time.Since(lastMotion) >= paintoverDelay

		if !damaged && !wantIDR && !wantRecovery && !paintoverDue && !b.reopenRequested.Load() && !b.intraRefreshDirty.Load() && !b.chromaDirty.Load() && planesValid {
			waitMs := 40
			if paintoverPending {
				rem := paintoverDelay - time.Since(lastMotion)
				if rem <= 0 {
					waitMs = 1
				} else if int(rem.Milliseconds())+1 < waitMs {
					waitMs = int(rem.Milliseconds()) + 1
				}
			} else {
				b.idle.Store(true)
			}

			select {
			case <-b.stopCh:
				return
			case <-b.wakeCh:
				continue
			default:
			}

			damaged = C.v8_engine_wait_damage_rects(
				eng,
				C.int(waitMs),
				&cRects[0],
				C.V8_MAX_DIRTY_RECTS,
				&nRectsC,
				&dirtyPctC,
			) != 0
			if damaged && b.waitTracker != nil {
				b.waitTracker.RecordChange(time.Now())
			}

			if b.reopenRequested.Load() || b.intraRefreshDirty.Load() || b.chromaDirty.Load() {
				continue
			}

			wantIDR = b.forceIDR.Swap(false)
			wantRecovery = b.ltrRecoveryPending.Swap(false)
			paintoverDue = paintoverPending && !lastMotion.IsZero() && time.Since(lastMotion) >= paintoverDelay
			if !damaged && !wantIDR && !wantRecovery && !paintoverDue {
				continue
			}
		}

		if b.reopenRequested.Load() || b.intraRefreshDirty.Load() || b.chromaDirty.Load() {
			continue
		}

		b.inputWoke.Store(false)
		captureTime := time.Now()
		lastCaptureAt = captureTime
		serverPtsUs := b.MonotonicPtsUs()

		if nextTick.IsZero() || captureTime.Before(nextTick) || captureTime.Sub(nextTick) > frameInterval*2 {
			nextTick = captureTime.Add(frameInterval)
		} else {
			nextTick = nextTick.Add(frameInterval)
		}

		b.idle.Store(false)

		flowDelta := float32(0)
		if b.flowCtl != nil {
			flowDelta = b.flowCtl.EffectiveCRFDelta(captureTime)
		}

		var fullGrabC C.int
		var rectsPtr *C.V8Rect
		var nrects int
		var targetCRF float32
		var useROI bool
		var isPaintover bool
		hasDirtyStats := false

		if !planesValid {
			C.v8_engine_clear_damage(eng)
			fullGrabC = 1
			wantIDR = true
			targetCRF = b.baseCRF + flowDelta
			if targetCRF > 51.0 {
				targetCRF = 51.0
			}
			useROI = false
			lastMotion = captureTime
			paintoverPending = targetCRF > PaintoverMinLastCRF
			hasDirtyStats = true
		} else if damaged {
			fullGrabC = 0
			nrects = int(nRectsC)
			if nrects <= 0 {
				cRects[0] = C.V8Rect{x0: 0, y0: 0, x1: C.int(engW), y1: C.int(engH)}
				nrects = 1
				dirtyPctC = 100.0
			}
			rectsPtr = &cRects[0]
			targetCRF, useROI = ComputeAdaptiveCRF(b.baseCRF, float32(dirtyPctC), flowDelta)
			lastMotion = captureTime
			paintoverPending = targetCRF > PaintoverMinLastCRF
			hasDirtyStats = true
		} else if paintoverDue && !wantIDR && !wantRecovery {
			// Crisp-on-Settle Paintover: ONE CRF 10.0 P-frame (force_idr = 0) 180ms after motion stops.
			fullGrabC = 0
			nrects = 0
			targetCRF = PaintoverCRF
			useROI = false
			isPaintover = true
			paintoverPending = false
		} else {
			// Forced IDR or LTR/intra-refresh recovery on a still screen: reuse persistent J444 planes (0 us grab/convert).
			fullGrabC = 0
			nrects = 0
			targetCRF = b.baseCRF + flowDelta
			if targetCRF > 51.0 {
				targetCRF = 51.0
			}
			useROI = false
			lastMotion = captureTime
			paintoverPending = targetCRF > PaintoverMinLastCRF
		}

		if wantRecovery && !wantIDR && planesValid {
			ackedFid := b.ltrAckedFrameID.Load()
			ltrRC := C.v8_request_ltr_recovery(eng, C.uint32_t(ackedFid))
			if ltrRC >= 0 {
				var rStats C.V8RecoveryStats
				C.v8_engine_get_recovery_stats(eng, &rStats)
				b.syncEngineRecoveryCount(uint64(rStats.ltr_recoveries))
			}
		}

		forceC := C.int(0)
		if wantIDR {
			forceC = 1
			useROI = false
		}
		useROIC := C.int(0)
		if useROI {
			useROIC = 1
		}

		var frame C.V8Frame
		rc := C.v8_engine_encode(
			eng,
			fullGrabC,
			rectsPtr,
			C.int(nrects),
			forceC,
			C.float(targetCRF),
			C.int(b.maxKbps),
			useROIC,
			&frame,
		)
		if rc < 0 {
			log.Printf("v8-h264: encode error %d (reopening engine)", int(rc))
			closeEngine()
			time.Sleep(100 * time.Millisecond)
			continue
		}
		planesValid = true
		if rc == 0 || frame.size <= 0 || frame.data == nil {
			continue
		}

		annexB := C.GoBytes(unsafe.Pointer(frame.data), frame.size)
		isKey := frame.is_keyframe != 0
		effCRF := float32(frame.effective_crf)
		if !isPaintover && effCRF > PaintoverMinLastCRF {
			paintoverPending = true
		}

		var flags byte
		if C.v8_engine_chroma_444(eng) != 0 {
			flags |= FlagV8Is444
		}
		if isKey {
			flags |= FlagV8IsKey
		}
		if isPaintover {
			flags |= FlagV8IsPaintover
		}

		grabUs := uint32(max(0, int(frame.grab_us)))
		convUs := uint32(max(0, int(frame.convert_us)))
		encUs := uint32(max(0, int(frame.encode_us)))

		fid := frameID
		frameID++

		hdr := V8FrameHeader{
			Magic:       WireMagicV8,
			Flags:       flags,
			Width:       uint16(engW),
			Height:      uint16(engH),
			Epoch:       curEpoch,
			FrameID:     fid,
			ServerPtsUs: serverPtsUs,
			GrabConvUs:  grabUs + convUs,
			EncUs:       encUs,
			CRFQ4:       EncodeCRFQ4(effCRF),
		}
		pkt := EncodeV8Frame(hdr, annexB)

		dirtyPctForStats := float64(frame.dirty_pct)
		if frame.has_changed_rect != 0 {
			cx := int(frame.changed_rect.x0)
			cy := int(frame.changed_rect.y0)
			cw := int(frame.changed_rect.x1 - frame.changed_rect.x0)
			ch := int(frame.changed_rect.y1 - frame.changed_rect.y0)
			b.SetLastChangedRect(cx, cy, cw, ch, true)
			dirtyPctForStats = float64(frame.changed_pct)
		} else {
			b.SetLastChangedRect(0, 0, 0, 0, false)
		}

		b.recordFrameStats(
			uint64(len(annexB)),
			uint64(grabUs),
			uint64(convUs),
			uint64(encUs),
			isKey,
			isPaintover,
			effCRF,
			dirtyPctForStats,
			int(frame.dirty_rects),
			hasDirtyStats,
		)

		b.broadcastFrame(pkt, curEpoch, fid, isKey, time.Now())
	}
}
