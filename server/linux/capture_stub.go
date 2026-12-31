//go:build !linux || !cgo

package main

import (
	"log"
	"time"
)

const pulseNativeCaptureCGO = false

func (b *V8Broadcaster) loop() {
	log.Printf("v8-h264: non-Linux/no-CGO stub capture loop active (build on Linux with CGO_ENABLED=1 for MIT-SHM + libx264 High 4:4:4)")
	for {
		if b.reopenRequested.Swap(false) || b.intraRefreshDirty.Swap(false) || b.chromaDirty.Swap(false) {
			b.epoch.Add(1)
			b.forceIDR.Store(true)
		}
		b.ltrRecoveryPending.Store(false)
		b.idle.Store(true)
		select {
		case <-b.stopCh:
			return
		case <-b.wakeCh:
		case <-time.After(500 * time.Millisecond):
		}
	}
}
