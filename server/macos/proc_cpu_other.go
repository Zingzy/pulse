//go:build !unix

package main

type cpuSampler struct{}

func readProcessCPUSec() (float64, bool) {
	return 0, false
}

func (c *cpuSampler) Sample() float64 {
	return 0
}
