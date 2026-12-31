//go:build darwin && cgo

package main

import (
	"fmt"
)

func probeVTOffscreenEncoder(label string, codec FrameCodec, chroma ChromaMode) DoctorCheck {
	const (
		probeW   = 1280
		probeH   = 720
		probeFPS = 60
	)
	enc, err := NewVTEncoder(EncoderConfig{
		Width:          probeW,
		Height:         probeH,
		FPS:            probeFPS,
		Codec:          codec,
		Chroma:         chroma,
		BitrateKbps:    6000,
		MaxBitrateKbps: 9000,
		LowLatency:     true,
	})
	if err != nil {
		return DoctorCheck{
			Name:   label,
			Status: "FAIL",
			Detail: fmt.Sprintf("init failed: %v", err),
		}
	}
	defer enc.Close()

	capSrc, err := NewDemoCapturerForChroma(probeW, probeH, probeFPS, chroma)
	if err != nil {
		return DoctorCheck{
			Name:   label,
			Status: "FAIL",
			Detail: fmt.Sprintf("synthetic IOSurface alloc failed: %v", err),
		}
	}
	defer capSrc.Stop()

	frame, err := capSrc.WaitFrame(50)
	if err != nil {
		return DoctorCheck{
			Name:   label,
			Status: "FAIL",
			Detail: fmt.Sprintf("synthetic frame failed: %v", err),
		}
	}
	defer frame.Release()

	out, err := enc.Encode(frame, true)
	if err != nil || out == nil || len(out.Data) == 0 {
		return DoctorCheck{
			Name:   label,
			Status: "FAIL",
			Detail: fmt.Sprintf("encode IDR failed: %v", err),
		}
	}

	codecStr, _ := enc.CodecInfo()
	status := "PASS"
	if !enc.UsingHardware() {
		status = "WARN"
	}
	return DoctorCheck{
		Name:   label,
		Status: status,
		Detail: fmt.Sprintf(
			"hw=%v (%s) codec=%s IDR=%d B in %.2fms",
			enc.UsingHardware(),
			enc.encoderID,
			codecStr,
			len(out.Data),
			float64(out.EncodeUs)/1000.0,
		),
	}
}

func runPlatformDoctorChecks() []DoctorCheck {
	checks := make([]DoctorCheck, 0, 3)

	checks = append(checks, probeVTOffscreenEncoder(
		"VideoToolbox HW H.264 4:2:0",
		CodecTypeH264,
		Chroma420,
	))

	checks = append(checks, probeVTOffscreenEncoder(
		"VideoToolbox HW HEVC 4:2:0",
		CodecTypeHEVC,
		Chroma420,
	))

	p444 := ProbeVTChroma444(CodecTypeHEVC)
	if p444.CreateStatus == 0 && p444.ProfileStatus == 0 && p444.EncodeStatus == 0 &&
		p444.UsingHardware && p444.SPSChromaIDC == 3 {
		encChk := probeVTOffscreenEncoder("VideoToolbox HW HEVC 4:4:4", CodecTypeHEVC, Chroma444)
		if encChk.Status == "PASS" {
			encChk.Detail = fmt.Sprintf(
				"SPS chroma_format_idc=3 (true 4:4:4), %s",
				encChk.Detail,
			)
		}
		checks = append(checks, encChk)
	} else {
		checks = append(checks, DoctorCheck{
			Name:   "VideoToolbox HW HEVC 4:4:4",
			Status: "WARN",
			Detail: fmt.Sprintf(
				"unavailable on this silicon (hw=%v profile=%d encode=%d sps_chroma_idc=%d id=%q); fall back to --chroma 420",
				p444.UsingHardware,
				p444.ProfileStatus,
				p444.EncodeStatus,
				p444.SPSChromaIDC,
				p444.EncoderID,
			),
		})
	}

	return checks
}
