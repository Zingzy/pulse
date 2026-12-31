package gpu

import (
	"errors"
	"sync"
	"testing"
)

func TestPipeWirePortalHandshakeAndSPADmaBufMetadata(t *testing.T) {
	createCall := BuildCreateSessionCall("tok1", "sess1")
	if createCall.Destination != PortalDest || createCall.Interface != PortalScreenCastIface || createCall.Method != "CreateSession" {
		t.Fatalf("unexpected CreateSession call: %+v", createCall)
	}

	selectCall := BuildSelectSourcesCall("/org/freedesktop/portal/desktop/session/1/sess1", "tok2", PipeWireCaptureConfig{
		SourceType:   PortalSourceTypeMonitor,
		CursorMode:   PortalCursorModeMetadata,
		RestoreToken: "restore-abc",
	})
	if selectCall.Method != "SelectSources" || selectCall.Options["restore_token"] != "restore-abc" {
		t.Fatalf("unexpected SelectSources call: %+v", selectCall)
	}

	startCall := BuildStartCall(selectCall.SessionPath, "tok3", "")
	if startCall.Method != "Start" {
		t.Fatalf("unexpected Start call: %+v", startCall)
	}
	openCall := BuildOpenPipeWireRemoteCall(selectCall.SessionPath)
	if openCall.Method != "OpenPipeWireRemote" {
		t.Fatalf("unexpected OpenPipeWireRemote call: %+v", openCall)
	}

	portalResp := `(uint32 0, {'streams': <[(uint32 47, {'position': <(0, 0)>, 'size': <(2560, 1440)>, 'source_type': <uint32 1>})]>})`
	streams, err := ParsePortalScreenCastStreams(portalResp)
	if err != nil {
		t.Fatalf("ParsePortalScreenCastStreams error: %v", err)
	}
	if len(streams) != 1 || streams[0].NodeID != 47 || streams[0].Width != 2560 || streams[0].Height != 1440 {
		t.Fatalf("unexpected parsed portal streams: %+v", streams)
	}

	meta := SPADmaBufMeta{
		DataType:  SPADataDmaBuf,
		FD:        42,
		Offset:    0,
		Stride:    2560 * 4,
		Size:      2560 * 1440 * 4,
		DRMFourCC: DRMFormatXRGB8888,
		Modifier:  DRMFormatModLinear,
		Width:     2560,
		Height:    1440,
		Sequence:  9,
	}
	desc, err := meta.ToDMABufDescriptor()
	if err != nil {
		t.Fatalf("ToDMABufDescriptor error: %v", err)
	}
	if FormatDRMFourCC(desc.DRMFourCC) != "XR24" || desc.Planes[0].FD != 42 || desc.Planes[0].Stride != 10240 {
		t.Fatalf("unexpected DMA-BUF descriptor: %+v", desc)
	}

	// Reject non-DMA-BUF SPA_DATA_MemPtr buffers on zero-copy path.
	memPtr := meta
	memPtr.DataType = SPADataMemPtr
	if _, err := memPtr.ToDMABufDescriptor(); !errors.Is(err, ErrDMABufUnsupported) {
		t.Fatalf("expected ErrDMABufUnsupported for SPA_DATA_MemPtr, got %v", err)
	}
}

func TestCaptureFallbackToX11SHM(t *testing.T) {
	fallbackMock := NewSyntheticDMABufCapturer(1280, 720, 60, DRMFormatXRGB8888, DRMFormatModLinear)
	chosen, err := SelectCaptureWithFallback(
		func() (FrameCapturer, error) {
			return nil, ErrBackendUnavailable
		},
		func() (FrameCapturer, error) {
			return fallbackMock, nil
		},
	)
	if err != nil {
		t.Fatalf("expected fallback capture to succeed, got %v", err)
	}
	if chosen != fallbackMock {
		t.Fatalf("expected fallback capturer instance")
	}
}

func TestZeroCopyDMABufPipelineConcurrentRaceClean(t *testing.T) {
	const (
		workers       = 4
		framesPerWork = 50
	)

	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for w := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			codec := CodecTypeH264
			chroma := Chroma444
			fourcc := DRMFormatXRGB8888
			if workerID%2 == 1 {
				codec = CodecTypeHEVC
				if workerID == 3 {
					chroma = Chroma420
					fourcc = DRMFormatNV12
				}
			}

			capturer := NewSyntheticDMABufCapturer(1920, 1080, 60, fourcc, DRMFormatModLinear)
			encoder, err := NewSyntheticAnnexBEncoder(EncoderConfig{
				Width:          1920,
				Height:         1080,
				FPS:            60,
				Codec:          codec,
				Chroma:         chroma,
				BitrateKbps:    10000,
				ZeroCopyDMABuf: true,
			}, "linux-zero-copy-test")
			if err != nil {
				errCh <- err
				return
			}
			defer func() { _ = encoder.Close() }()

			rep, err := RunZeroCopyPipeline(capturer, encoder, codec, uint32(workerID+1), framesPerWork)
			if err != nil {
				errCh <- err
				return
			}
			if rep.FramesProcessed != framesPerWork || rep.ZeroCopyFrames != framesPerWork {
				errCh <- errors.New("frame count or zero-copy count mismatch")
				return
			}
			if capturer.EmittedCount() != capturer.ReleasedCount() {
				errCh <- errors.New("DMA-BUF frame leak: emitted != released")
				return
			}
			if encoder.ZeroCopyHits() != framesPerWork {
				errCh <- errors.New("encoder did not observe all zero-copy DMA-BUF frames")
				return
			}
			if !rep.ParamSets.HasIDR || len(rep.ParamSets.SPS) == 0 || len(rep.ParamSets.PPS) == 0 {
				errCh <- errors.New("missing SPS/PPS/IDR in keyframe")
				return
			}
		}(w)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent zero-copy pipeline error: %v", err)
	}
}

// BenchmarkPipelineZeroCopyDMABuf (PipelineBench) measures end-to-end zero-copy metadata handoff
// from FrameCapturer -> VideoEncoder -> 0x06 binary wire packet with zero CPU pixel copies.
func BenchmarkPipelineZeroCopyDMABuf(b *testing.B) {
	capturer := NewSyntheticDMABufCapturer(2560, 1440, 120, DRMFormatXRGB8888, DRMFormatModLinear)
	encoder, err := NewSyntheticAnnexBEncoder(EncoderConfig{
		Width:          2560,
		Height:         1440,
		FPS:            120,
		Codec:          CodecTypeHEVC,
		Chroma:         Chroma444,
		BitrateKbps:    16000,
		ZeroCopyDMABuf: true,
	}, "pipeline-bench-dmabuf")
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = encoder.Close() }()

	if err := capturer.Start(); err != nil {
		b.Fatal(err)
	}
	defer func() { _ = capturer.Stop() }()

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		frame, err := capturer.WaitFrame(10)
		if err != nil {
			b.Fatal(err)
		}
		if len(frame.BGRA) != 0 || !frame.IsZeroCopyDMABuf() {
			frame.Release()
			b.Fatal("expected zero-copy DMA-BUF frame without host BGRA buffer")
		}
		enc, err := encoder.Encode(frame, i == 0)
		frame.Release()
		if err != nil {
			b.Fatal(err)
		}
		pkt, err := EncodeFramePacket(1, uint32(i+1), frame, enc)
		if err != nil {
			b.Fatal(err)
		}
		if len(pkt) <= WireHeaderLenV8 || pkt[0] != WireMagicV8 {
			b.Fatalf("invalid 0x06 wire packet len=%d", len(pkt))
		}
	}
	b.StopTimer()

	if capturer.EmittedCount() != capturer.ReleasedCount() {
		b.Fatalf("DMA-BUF leak in benchmark: emitted=%d released=%d",
			capturer.EmittedCount(), capturer.ReleasedCount())
	}
}
