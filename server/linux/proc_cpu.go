package main

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cpuSampler struct {
	mu          sync.Mutex
	lastWall    time.Time
	lastCPUSec  float64
	lastPct     float64
	initialized bool
}

func readProcCPUSec(pid int) (float64, bool) {
	path := "/proc/self/stat"
	if pid > 0 {
		path = "/proc/" + strconv.Itoa(pid) + "/stat"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	s := string(data)
	rparen := strings.LastIndexByte(s, ')')
	if rparen < 0 || rparen+2 >= len(s) {
		return 0, false
	}
	fields := strings.Fields(s[rparen+2:])
	if len(fields) < 13 {
		return 0, false
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return float64(utime+stime) / 100.0, true
}

func (c *cpuSampler) Sample(extraPids ...int) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if c.initialized && now.Sub(c.lastWall) < 250*time.Millisecond {
		return c.lastPct
	}
	total, ok := readProcCPUSec(0)
	if !ok {
		return c.lastPct
	}
	for _, pid := range extraPids {
		if pid > 0 {
			if sec, ok2 := readProcCPUSec(pid); ok2 {
				total += sec
			}
		}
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
