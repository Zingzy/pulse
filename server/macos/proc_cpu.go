//go:build unix

package main

import (
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

type cpuSampler struct {
	mu          sync.Mutex
	lastWall    time.Time
	lastCPUSec  float64
	lastPct     float64
	initialized bool
}

func readProcessCPUSec() (float64, bool) {
	var ru unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &ru); err != nil {
		return 0, false
	}
	userSec := float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6
	sysSec := float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
	return userSec + sysSec, true
}

func (c *cpuSampler) Sample() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.initialized && now.Sub(c.lastWall) < 250*time.Millisecond {
		return c.lastPct
	}
	total, ok := readProcessCPUSec()
	if !ok {
		return c.lastPct
	}
	if !c.initialized {
		c.initialized = true
		c.lastWall = now
		c.lastCPUSec = total
		c.lastPct = 0
		return 0
	}
	dt := now.Sub(c.lastWall).Seconds()
	if dt <= 0 {
		return c.lastPct
	}
	dcpu := total - c.lastCPUSec
	if dcpu < 0 {
		dcpu = 0
	}
	c.lastWall = now
	c.lastCPUSec = total
	c.lastPct = (dcpu / dt) * 100.0
	return c.lastPct
}
