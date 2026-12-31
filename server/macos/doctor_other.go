//go:build !darwin || !cgo

package main

import "runtime"

func runPlatformDoctorChecks() []DoctorCheck {
	return []DoctorCheck{
		{
			Name:   "Hardware Video Encoder",
			Status: "WARN",
			Detail: "VideoToolbox requires darwin/arm64 cgo; current platform " + runtime.GOOS + "/" + runtime.GOARCH + " uses NVENC/VAAPI stubs",
		},
	}
}
