package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"pulse-linux-gpu/gpu"
)

// FlagV8IsHEVC marks HEVC Annex-B frames in the wire 0x06 header flags byte (bit 3, 0x08).
const FlagV8IsHEVC byte = gpu.FlagV8IsHEVC

// LinuxBackendSelection captures the resolved Linux hardware or software capture/encoder
// pipeline chosen by SelectLinuxBackend from CLI/env flags and live GPU probing.
type LinuxBackendSelection struct {
	RequestedEncoder string
	RequestedCapture string
	Encoder          string // "nvenc", "vaapi", or "x264"
	Capture          string // "pipewire" or "x11"
	Codec            gpu.FrameCodec
	Chroma           gpu.ChromaMode
	ZeroCopy         bool
	Hardware         bool
	Fallback         bool
	FallbackReason   string
	DRMRenderNode    string
	Capabilities     gpu.GPUCapabilities
}

// EncoderBackendName returns the canonical encoder backend name reported in stats/logs.
func (s LinuxBackendSelection) EncoderBackendName() string {
	switch s.Encoder {
	case "nvenc", "vaapi":
		return s.Encoder
	default:
		return "libx264-444"
	}
}

// CaptureBackendName returns the canonical capture backend name reported in stats/logs.
func (s LinuxBackendSelection) CaptureBackendName() string {
	if s.Capture == "pipewire" {
		return "pipewire-dmabuf"
	}
	return "x11-shm"
}

// String formats a compact human-readable summary of the selected pipeline.
func (s LinuxBackendSelection) String() string {
	return fmt.Sprintf(
		"capture=%s encoder=%s codec=%s chroma=%s hw=%v zero_copy=%v fallback=%v",
		s.CaptureBackendName(),
		s.EncoderBackendName(),
		s.Codec,
		s.Chroma,
		s.Hardware,
		s.ZeroCopy,
		s.Fallback,
	)
}

func normalizeEncoderFlag(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "auto", true
	case "nvenc", "nvidia":
		return "nvenc", true
	case "vaapi", "va-api":
		return "vaapi", true
	case "x264", "libx264", "libx264-444", "software", "cpu":
		return "x264", true
	default:
		return strings.ToLower(strings.TrimSpace(raw)), false
	}
}

func normalizeCaptureFlag(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "auto", true
	case "pipewire", "pipewire-dmabuf", "pw", "wayland":
		return "pipewire", true
	case "x11", "x11-shm", "xshm":
		return "x11", true
	default:
		return strings.ToLower(strings.TrimSpace(raw)), false
	}
}

func findEncoderBackend(caps gpu.GPUCapabilities, name string) (gpu.EncoderBackendInfo, bool) {
	for _, e := range caps.EncoderBackends {
		if e.Name == name {
			return e, true
		}
	}
	return gpu.EncoderBackendInfo{}, false
}

func findCaptureBackend(caps gpu.GPUCapabilities, name string) (gpu.CaptureBackendInfo, bool) {
	for _, c := range caps.CaptureBackends {
		if c.Name == name {
			return c, true
		}
	}
	return gpu.CaptureBackendInfo{}, false
}

func pickHardwareCodecChroma(enc gpu.EncoderBackendInfo) (gpu.FrameCodec, gpu.ChromaMode) {
	if enc.SupportsHEVC444 {
		return gpu.CodecTypeHEVC, gpu.Chroma444
	}
	if enc.SupportsH264444 {
		return gpu.CodecTypeH264, gpu.Chroma444
	}
	if enc.SupportsHEVC {
		return gpu.CodecTypeHEVC, gpu.Chroma420
	}
	return gpu.CodecTypeH264, gpu.Chroma420
}

// SelectLinuxBackend probes available Linux GPU encoders (NVENC, VAAPI) and capture paths
// (PipeWire DMA-BUF, X11 MIT-SHM) and selects the best matching pipeline, cleanly falling
// back to libx264 High 4:4:4 (pulse-fast) whenever Linux GPU hardware is unavailable.
func SelectLinuxBackend(encFlag, capFlag string) LinuxBackendSelection {
	return selectLinuxBackendFromCaps(gpu.ProbeLinuxGPU(), encFlag, capFlag)
}

func selectLinuxBackendFromCaps(caps gpu.GPUCapabilities, encFlag, capFlag string) LinuxBackendSelection {
	encReq, encValid := normalizeEncoderFlag(encFlag)
	capReq, capValid := normalizeCaptureFlag(capFlag)

	nvencInfo, _ := findEncoderBackend(caps, "nvenc")
	vaapiInfo, _ := findEncoderBackend(caps, "vaapi")
	pwInfo, _ := findCaptureBackend(caps, "pipewire-dmabuf")

	sel := LinuxBackendSelection{
		RequestedEncoder: encReq,
		RequestedCapture: capReq,
		Encoder:          "x264",
		Capture:          "x11",
		Codec:            gpu.CodecTypeH264,
		Chroma:           gpu.Chroma444,
		Capabilities:     caps,
	}

	reasons := make([]string, 0, 2)
	var chosenEnc gpu.EncoderBackendInfo

	switch {
	case !encValid:
		sel.Encoder = "x264"
		sel.Fallback = true
		reasons = append(reasons, fmt.Sprintf("unknown encoder %q; falling back to libx264 High 4:4:4 (pulse-fast)", encFlag))
	case encReq == "x264":
		sel.Encoder = "x264"
		sel.Hardware = false
		sel.Codec = gpu.CodecTypeH264
		sel.Chroma = gpu.Chroma444
	case encReq == "nvenc":
		if nvencInfo.Available {
			sel.Encoder = "nvenc"
			sel.Hardware = true
			chosenEnc = nvencInfo
			sel.Codec, sel.Chroma = pickHardwareCodecChroma(nvencInfo)
		} else {
			sel.Encoder = "x264"
			sel.Fallback = true
			reasons = append(reasons, "nvenc unavailable; falling back to libx264 High 4:4:4 (pulse-fast)")
		}
	case encReq == "vaapi":
		if vaapiInfo.Available {
			sel.Encoder = "vaapi"
			sel.Hardware = true
			sel.DRMRenderNode = vaapiInfo.DevicePath
			chosenEnc = vaapiInfo
			sel.Codec, sel.Chroma = pickHardwareCodecChroma(vaapiInfo)
		} else {
			sel.Encoder = "x264"
			sel.Fallback = true
			reasons = append(reasons, "vaapi unavailable; falling back to libx264 High 4:4:4 (pulse-fast)")
		}
	default: // "auto": nvenc -> vaapi -> x264
		if nvencInfo.Available {
			sel.Encoder = "nvenc"
			sel.Hardware = true
			chosenEnc = nvencInfo
			sel.Codec, sel.Chroma = pickHardwareCodecChroma(nvencInfo)
		} else if vaapiInfo.Available {
			sel.Encoder = "vaapi"
			sel.Hardware = true
			sel.DRMRenderNode = vaapiInfo.DevicePath
			chosenEnc = vaapiInfo
			sel.Codec, sel.Chroma = pickHardwareCodecChroma(vaapiInfo)
		} else {
			sel.Encoder = "x264"
			sel.Fallback = true
			reasons = append(reasons, "no Linux GPU encoder available; falling back to libx264 High 4:4:4 (pulse-fast)")
		}
	}

	switch {
	case !capValid:
		sel.Capture = "x11"
		sel.Fallback = true
		reasons = append(reasons, fmt.Sprintf("unknown capture %q; falling back to x11", capFlag))
	case capReq == "x11":
		sel.Capture = "x11"
	case capReq == "pipewire":
		if pwInfo.Available {
			sel.Capture = "pipewire"
		} else {
			sel.Capture = "x11"
			sel.Fallback = true
			reasons = append(reasons, "pipewire-dmabuf unavailable; falling back to x11")
		}
	default: // "auto": pipewire -> x11
		if pwInfo.Available {
			sel.Capture = "pipewire"
		} else {
			sel.Capture = "x11"
		}
	}

	sel.ZeroCopy = sel.Capture == "pipewire" && sel.Hardware && chosenEnc.ZeroCopyDMABuf
	if len(reasons) > 0 {
		sel.FallbackReason = strings.Join(reasons, "; ")
	}
	return sel
}

func openLinuxGPUBackend(
	sel LinuxBackendSelection,
	display string,
	width, height, fps int,
	baseCRF float32,
	maxKbps int,
) (gpu.FrameCapturer, gpu.VideoEncoder, error) {
	if !sel.Hardware {
		return nil, nil, nil
	}

	var capSrc gpu.FrameCapturer
	var capErr error
	switch sel.Capture {
	case "pipewire":
		pwFD, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("PULSE_PIPEWIRE_FD")))
		if pwFD <= 0 {
			return nil, nil, fmt.Errorf("%w: PipeWire remote fd not negotiated (set PULSE_PIPEWIRE_FD or use X11 fallback)", gpu.ErrPermissionDenied)
		}
		pwNode, _ := strconv.ParseUint(strings.TrimSpace(os.Getenv("PULSE_PIPEWIRE_NODE_ID")), 10, 32)
		capSrc, capErr = gpu.NewPipeWireCapturer(gpu.PipeWireCaptureConfig{
			Width:        width,
			Height:       height,
			FPS:          fps,
			PreferDMABuf: true,
			PipeWireFD:   pwFD,
			NodeID:       uint32(pwNode),
		})
	default:
		capSrc, capErr = gpu.NewX11SHMCapturer(gpu.X11SHMConfig{
			Display: display,
			Width:   width,
			Height:  height,
			FPS:     fps,
		})
	}
	if capErr != nil {
		return nil, nil, capErr
	}

	encCfg := gpu.EncoderConfig{
		Width:          width,
		Height:         height,
		FPS:            fps,
		Codec:          sel.Codec,
		Chroma:         sel.Chroma,
		BitrateKbps:    maxKbps,
		MaxBitrateKbps: maxKbps,
		BaseCRF:        baseCRF,
		LowLatency:     true,
		DRMRenderNode:  sel.DRMRenderNode,
		PreferLowPower: true,
		ZeroCopyDMABuf: sel.ZeroCopy,
	}

	var enc gpu.VideoEncoder
	var encErr error
	switch sel.Encoder {
	case "nvenc":
		enc, encErr = gpu.NewNVENCEncoder(encCfg)
	case "vaapi":
		enc, encErr = gpu.NewVAAPIEncoder(encCfg)
	default:
		_ = capSrc.Stop()
		return nil, nil, fmt.Errorf("%w: unsupported hardware encoder %q", gpu.ErrInvalidConfig, sel.Encoder)
	}
	if encErr != nil {
		_ = capSrc.Stop()
		return nil, nil, encErr
	}
	return capSrc, enc, nil
}

func (b *V8Broadcaster) applyGPUBackendMetadata(capSrc gpu.FrameCapturer, enc gpu.VideoEncoder) {
	if b == nil || capSrc == nil || enc == nil {
		return
	}
	codec, profile := enc.CodecInfo()
	cw, ch := capSrc.Dimensions()
	b.mu.Lock()
	if cw > 0 && ch > 0 {
		b.width = cw
		b.height = ch
	}
	b.engine = "v8-linux-gpu"
	if codec != "" {
		b.codec = codec
	}
	if profile != "" {
		b.profile = profile
	}
	is444 := strings.Contains(strings.ToLower(profile), "444") ||
		strings.Contains(strings.ToLower(profile), "rext") ||
		strings.HasPrefix(strings.ToLower(codec), "avc1.f4") ||
		strings.HasPrefix(strings.ToLower(codec), "hvc1.4")
	b.chroma444.Store(is444)
	if eb := enc.Backend(); eb != "" {
		b.encoderBackend = eb
	}
	if cb := capSrc.Backend(); cb != "" {
		b.captureBackend = cb
	}
	b.mu.Unlock()
}

// NewV8BroadcasterWithGPUBackend constructs a V8Broadcaster driven by a Linux GPU
// FrameCapturer + VideoEncoder (NVENC / VAAPI / PipeWire DMA-BUF) streaming wire 0x06
// Annex-B frames through the exact same broadcastFrame, FlowController, Adaptive FEC,
// 0x09 cursor, scrollAck, and 0x04 audio pipeline as the libx264 engine.
func NewV8BroadcasterWithGPUBackend(
	display string,
	preset string,
	width, height, fps int,
	baseCRF float32,
	maxKbps int,
	capSrc gpu.FrameCapturer,
	enc gpu.VideoEncoder,
) *V8Broadcaster {
	if capSrc == nil || enc == nil {
		return NewV8Broadcaster(display, preset, width, height, fps, baseCRF, maxKbps)
	}
	b := newV8BroadcasterBase(display, preset, width, height, fps, baseCRF, maxKbps)
	b.applyGPUBackendMetadata(capSrc, enc)
	b.loopStarted.Store(true)
	go func() {
		defer close(b.loopDone)
		runGPUBackendLoop(b, capSrc, enc)
	}()
	return b
}

func stopGPUTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func startGPUClipboardPoller(b *V8Broadcaster) chan struct{} {
	stopCh := make(chan struct{})
	go func() {
		b.SeedClipboard()
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-b.stopCh:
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

func computeFlowBitrateKbps(maxKbps int, flowDelta float32) int {
	if maxKbps <= 0 {
		maxKbps = DefaultMaxKbps
	}
	if flowDelta <= 0 {
		return maxKbps
	}
	// Each +6 CRF steps halves target bitrate down to MinBitrateKbps.
	scale := 1.0 - float64(flowDelta)/18.0
	if scale < 0.25 {
		scale = 0.25
	}
	target := int(float64(maxKbps) * scale)
	if target < gpu.MinBitrateKbps {
		target = gpu.MinBitrateKbps
	}
	if target > maxKbps {
		target = maxKbps
	}
	return target
}

func runGPUBackendLoop(b *V8Broadcaster, capSrc gpu.FrameCapturer, enc gpu.VideoEncoder) {
	if b == nil || capSrc == nil || enc == nil {
		return
	}
	b.applyGPUBackendMetadata(capSrc, enc)

	fps := b.fps
	if fps <= 0 {
		fps = 60
	}
	frameInterval := time.Second / time.Duration(fps)
	intervalMs := float64(frameInterval.Microseconds()) / 1000.0
	waitTimeoutMs := int(frameInterval.Milliseconds())
	if waitTimeoutMs < 10 {
		waitTimeoutMs = 10
	}

	var curEpoch uint32
	var frameID uint32
	var nextTick time.Time
	var lastCaptureAt time.Time
	var clipStop chan struct{}
	capStarted := false
	lastBitrateKbps := b.maxKbps

	paceTimer := time.NewTimer(time.Hour)
	stopGPUTimer(paceTimer)
	defer paceTimer.Stop()

	stopCapture := func() {
		if clipStop != nil {
			close(clipStop)
			clipStop = nil
		}
		if capStarted {
			_ = capSrc.Stop()
			capStarted = false
		}
	}
	defer stopCapture()

	for {
		select {
		case <-b.stopCh:
			return
		default:
		}

		if b.viewerCount() == 0 {
			b.idle.Store(true)
			if capStarted {
				stopCapture()
			}
			if b.reopenRequested.Swap(false) || b.intraRefreshDirty.Swap(false) {
				b.epoch.Add(1)
				b.forceIDR.Store(true)
			}
			nextTick = time.Time{}
			lastCaptureAt = time.Time{}
			select {
			case <-b.stopCh:
				return
			case <-b.wakeCh:
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}

		if !capStarted {
			b.reopenRequested.Store(false)
			b.intraRefreshDirty.Store(false)
			if err := capSrc.Start(); err != nil {
				log.Printf("v8-gpu: capturer (%s) start error: %v", capSrc.Backend(), err)
				select {
				case <-b.stopCh:
					return
				case <-time.After(250 * time.Millisecond):
				}
				continue
			}
			capStarted = true
			clipStop = startGPUClipboardPoller(b)
			b.applyGPUBackendMetadata(capSrc, enc)
			curEpoch = b.epoch.Add(1)
			frameID = 0
			nextTick = time.Time{}
			lastCaptureAt = time.Time{}
			b.forceIDR.Store(true)
		}

		if b.reopenRequested.Swap(false) || b.intraRefreshDirty.Swap(false) {
			curEpoch = b.epoch.Add(1)
			frameID = 0
			b.forceIDR.Store(true)
		}

		if !nextTick.IsZero() && !b.forceIDR.Load() && !b.ltrRecoveryPending.Load() && !b.reopenRequested.Load() && !b.intraRefreshDirty.Load() {
			for {
				rem := time.Until(nextTick)
				if rem <= 0 {
					break
				}
				select {
				case <-b.stopCh:
					return
				default:
				}
				if b.viewerCount() == 0 || b.forceIDR.Load() || b.ltrRecoveryPending.Load() || b.reopenRequested.Load() || b.intraRefreshDirty.Load() {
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
						case <-b.stopCh:
							stopGPUTimer(paceTimer)
							return
						case <-paceTimer.C:
						case <-b.wakeCh:
							stopGPUTimer(paceTimer)
						}
					}
					break
				}
				paceTimer.Reset(rem)
				select {
				case <-b.stopCh:
					stopGPUTimer(paceTimer)
					return
				case <-paceTimer.C:
				case <-b.wakeCh:
					stopGPUTimer(paceTimer)
					if b.inputWoke.Swap(false) {
						target := computeInputWakeTarget(time.Now(), lastCaptureAt, nextTick)
						if wait := time.Until(target); wait > 0 {
							paceTimer.Reset(wait)
							select {
							case <-b.stopCh:
								stopGPUTimer(paceTimer)
								return
							case <-paceTimer.C:
							case <-b.wakeCh:
								stopGPUTimer(paceTimer)
							}
						}
						goto paced
					}
				}
			}
		}
	paced:
		select {
		case <-b.stopCh:
			return
		default:
		}
		if b.viewerCount() == 0 || b.reopenRequested.Load() || b.intraRefreshDirty.Load() {
			continue
		}

		if !b.forceIDR.Load() && !b.ltrRecoveryPending.Load() && b.flowCtl != nil && !b.flowCtl.FlowOK(time.Now(), intervalMs) {
			paceTimer.Reset(4 * time.Millisecond)
			select {
			case <-b.stopCh:
				stopGPUTimer(paceTimer)
				return
			case <-paceTimer.C:
			case <-b.wakeCh:
				stopGPUTimer(paceTimer)
			}
			continue
		}

		frame, err := capSrc.WaitFrame(waitTimeoutMs)
		select {
		case <-b.stopCh:
			if frame != nil {
				frame.Release()
			}
			return
		default:
		}
		if err != nil {
			if frame != nil {
				frame.Release()
			}
			if errors.Is(err, gpu.ErrNoFrameAvailable) {
				continue
			}
			log.Printf("v8-gpu: capturer (%s) frame error: %v", capSrc.Backend(), err)
			stopCapture()
			select {
			case <-b.stopCh:
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		if frame == nil {
			continue
		}

		b.inputWoke.Store(false)
		captureTime := time.Now()
		lastCaptureAt = captureTime
		if b.waitTracker != nil {
			b.waitTracker.RecordChange(captureTime)
		}
		if nextTick.IsZero() || captureTime.Before(nextTick) || captureTime.Sub(nextTick) > frameInterval*2 {
			nextTick = captureTime.Add(frameInterval)
		} else {
			nextTick = nextTick.Add(frameInterval)
		}
		b.idle.Store(false)

		if b.flowCtl != nil {
			flowDelta := b.flowCtl.EffectiveCRFDelta(captureTime)
			targetKbps := computeFlowBitrateKbps(b.maxKbps, flowDelta)
			if targetKbps != lastBitrateKbps {
				if rateErr := enc.UpdateRate(targetKbps, b.baseCRF+flowDelta); rateErr == nil {
					lastBitrateKbps = targetKbps
				}
			}
		}

		wantIDR := b.forceIDR.Swap(false) || frameID == 0
		if b.ltrRecoveryPending.Swap(false) {
			wantIDR = true
		}

		serverPtsUs := b.MonotonicPtsUs()
		if frame.PtsUs == 0 {
			frame.PtsUs = serverPtsUs
		}

		encFrame, encErr := enc.Encode(frame, wantIDR)
		frameW, frameH := frame.Width, frame.Height
		grabUs := frame.GrabUs
		convUs := frame.ConvertUs
		dirtyPct := float64(frame.DirtyPct)
		dirtyRects := frame.DirtyRects
		hasDirty := frame.HasDirty
		frame.Release()

		if encErr != nil {
			if errors.Is(encErr, gpu.ErrEncoderClosed) {
				return
			}
			log.Printf("v8-gpu: encoder (%s) error: %v", enc.Backend(), encErr)
			select {
			case <-b.stopCh:
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		if encFrame == nil || len(encFrame.Data) == 0 {
			continue
		}

		if frameW <= 0 || frameH <= 0 {
			frameW, frameH = b.Dimensions()
		}

		flags := gpu.BuildV8Flags(encFrame.IsKeyframe, false, encFrame.Is444, encFrame.IsHEVC)
		effCRF := encFrame.EffectiveCRF
		if effCRF <= 0 {
			effCRF = b.baseCRF
		}
		fid := frameID
		frameID++

		hdr := V8FrameHeader{
			Magic:       WireMagicV8,
			Flags:       flags,
			Width:       uint16(frameW),
			Height:      uint16(frameH),
			Epoch:       curEpoch,
			FrameID:     fid,
			ServerPtsUs: serverPtsUs,
			GrabConvUs:  grabUs + convUs,
			EncUs:       encFrame.EncodeUs,
			CRFQ4:       EncodeCRFQ4(effCRF),
		}
		pkt := EncodeV8Frame(hdr, encFrame.Data)

		b.recordFrameStats(
			uint64(len(encFrame.Data)),
			uint64(grabUs),
			uint64(convUs),
			uint64(encFrame.EncodeUs),
			encFrame.IsKeyframe,
			false,
			effCRF,
			dirtyPct,
			dirtyRects,
			hasDirty,
		)
		b.broadcastFrame(pkt, curEpoch, fid, encFrame.IsKeyframe, time.Now())
	}
}
