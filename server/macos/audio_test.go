package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestAudio0x04HeaderRoundTripAndByteLayout(t *testing.T) {
	pcm := make([]byte, AudioDefaultPCMBytes)
	for i := 0; i < AudioDefaultSamplesCh*2; i++ {
		binary.LittleEndian.PutUint16(pcm[i*2:i*2+2], uint16(int16((i%32)-16)*100))
	}
	hdr := AudioFrameHeader{
		Magic:       WireMagicAudio,
		Codec:       AudioCodecPCM16,
		Channels:    2,
		FrameMs:     20,
		SampleRate:  48000,
		Seq:         42,
		ServerPtsUs: 0x0102030405060708,
	}

	pkt := EncodeAudioFrame(hdr, pcm)
	if AudioWireHeaderLen != 20 {
		t.Fatalf("AudioWireHeaderLen = %d, want 20", AudioWireHeaderLen)
	}
	if len(pkt) != AudioWireHeaderLen+len(pcm) {
		t.Fatalf("packet len = %d, want %d", len(pkt), AudioWireHeaderLen+len(pcm))
	}
	if pkt[0] != 0x04 {
		t.Fatalf("offset 0 magic = 0x%02x, want 0x04", pkt[0])
	}
	if pkt[1] != AudioCodecPCM16 {
		t.Fatalf("offset 1 codec = 0x%02x, want %d", pkt[1], AudioCodecPCM16)
	}
	if pkt[2] != 2 {
		t.Fatalf("offset 2 channels = %d, want 2", pkt[2])
	}
	if pkt[3] != 20 {
		t.Fatalf("offset 3 frameMs = %d, want 20", pkt[3])
	}
	if got := binary.LittleEndian.Uint32(pkt[4:8]); got != 48000 {
		t.Fatalf("offset 4..8 sampleRate = %d, want 48000", got)
	}
	if got := binary.LittleEndian.Uint32(pkt[8:12]); got != 42 {
		t.Fatalf("offset 8..12 seq = %d, want 42", got)
	}
	if got := binary.LittleEndian.Uint64(pkt[12:20]); got != 0x0102030405060708 {
		t.Fatalf("offset 12..20 serverPtsUs = 0x%x", got)
	}

	dec, outPCM, err := DecodeAudioFrame(pkt)
	if err != nil {
		t.Fatalf("DecodeAudioFrame error: %v", err)
	}
	if dec != hdr {
		t.Fatalf("decoded header = %+v, want %+v", dec, hdr)
	}
	if !bytes.Equal(outPCM, pcm) {
		t.Fatalf("PCM payload mismatch")
	}

	// Verify Opus (codec=2) variable-length payload round-trips without PCM alignment restriction.
	opusPayload := []byte{0xf8, 0xff, 0xfe, 0x11, 0x22, 0x33, 0x44}
	opusHdr := AudioFrameHeader{
		Magic:       WireMagicAudio,
		Codec:       AudioCodecOpus,
		Channels:    2,
		FrameMs:     20,
		SampleRate:  48000,
		Seq:         99,
		ServerPtsUs: 12345678,
	}
	opusPkt := EncodeAudioFrame(opusHdr, opusPayload)
	decOpus, outOpus, err := DecodeAudioFrame(opusPkt)
	if err != nil {
		t.Fatalf("DecodeAudioFrame(opus) error: %v", err)
	}
	if decOpus != opusHdr || !bytes.Equal(outOpus, opusPayload) {
		t.Fatalf("Opus round-trip mismatch: hdr=%+v payload=%x", decOpus, outOpus)
	}

	if _, _, err := DecodeAudioFrame(pkt[:AudioWireHeaderLen-1]); err == nil {
		t.Fatalf("expected error on truncated 0x04 packet")
	}
	bad := append([]byte(nil), pkt...)
	bad[0] = 0x06
	if _, _, err := DecodeAudioFrame(bad); err == nil {
		t.Fatalf("expected error on wrong magic")
	}
	badCodec := append([]byte(nil), pkt...)
	badCodec[1] = 99
	if _, _, err := DecodeAudioFrame(badCodec); err == nil {
		t.Fatalf("expected error on unknown codec")
	}
}

func TestDynamicOpusEncoderCompressesPCM16(t *testing.T) {
	enc, err := TryOpenDynamicOpusEncoder(AudioDefaultSampleRate, AudioDefaultChannels, OpusDefaultBitrateBps)
	if err != nil {
		t.Skipf("libopus unavailable via dlopen on this host: %v", err)
	}
	defer enc.Close()

	src := NewDemoAudioSource()
	totalPCM := 0
	totalOpus := 0
	for i := 0; i < 10; i++ {
		src.mu.Lock()
		pcm := src.renderFrameLocked()
		src.mu.Unlock()

		codec, opusPayload, err := enc.Encode(pcm)
		if err != nil {
			t.Fatalf("frame %d enc.Encode failed: %v", i, err)
		}
		if codec != AudioCodecOpus {
			t.Fatalf("frame %d codec = %d, want %d (Opus)", i, codec, AudioCodecOpus)
		}
		if len(opusPayload) == 0 || len(opusPayload) >= len(pcm)/4 {
			t.Fatalf("frame %d unexpected opus size %d (pcm=%d)", i, len(opusPayload), len(pcm))
		}

		pkt := EncodeAudioFrame(AudioFrameHeader{
			Magic:       WireMagicAudio,
			Codec:       codec,
			Channels:    AudioDefaultChannels,
			FrameMs:     AudioDefaultFrameMs,
			SampleRate:  AudioDefaultSampleRate,
			Seq:         uint32(i),
			ServerPtsUs: uint64(i) * 20000,
		}, opusPayload)
		dec, payload, err := DecodeAudioFrame(pkt)
		if err != nil {
			t.Fatalf("frame %d DecodeAudioFrame failed: %v", i, err)
		}
		if dec.Codec != AudioCodecOpus || dec.Seq != uint32(i) || !bytes.Equal(payload, opusPayload) {
			t.Fatalf("frame %d wire round-trip mismatch: dec=%+v", i, dec)
		}
		totalPCM += len(pcm)
		totalOpus += len(opusPayload)
	}
	if totalOpus >= totalPCM/6 {
		t.Fatalf("expected strong Opus compression ratio, got opus=%dB pcm=%dB", totalOpus, totalPCM)
	}

	if err := enc.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, _, err := enc.Encode(make([]byte, AudioDefaultPCMBytes)); err == nil {
		t.Fatalf("expected error when encoding after Close()")
	}
}

func TestDemoAudioSource_440HzSine48kStereo(t *testing.T) {
	src := NewDemoAudioSource()
	if err := src.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer src.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Collect 5 consecutive 20ms frames = 100ms (4800 stereo frames).
	var left []int16
	for f := 0; f < 5; f++ {
		pcm, _, flags, err := src.NextPCM(ctx)
		if err != nil {
			t.Fatalf("NextPCM(%d) error: %v", f, err)
		}
		if len(pcm) != AudioDefaultPCMBytes {
			t.Fatalf("frame %d len = %d, want %d", f, len(pcm), AudioDefaultPCMBytes)
		}
		if flags&(AudioFlagPCM16|AudioFlagDemo) != (AudioFlagPCM16 | AudioFlagDemo) {
			t.Fatalf("unexpected flags 0x%02x", flags)
		}
		for i := 0; i < AudioDefaultSamplesCh; i++ {
			l := int16(binary.LittleEndian.Uint16(pcm[i*4 : i*4+2]))
			r := int16(binary.LittleEndian.Uint16(pcm[i*4+2 : i*4+4]))
			if l != r {
				t.Fatalf("frame %d sample %d stereo mismatch L=%d R=%d", f, i, l, r)
			}
			left = append(left, l)
		}
	}

	// Count rising zero-crossings over 0.1s -> expect ~44 cycles (440 Hz).
	crossings := 0
	var peak int16
	for i := 1; i < len(left); i++ {
		if left[i-1] < 0 && left[i] >= 0 {
			crossings++
		}
		if v := left[i]; v > peak {
			peak = v
		}
	}
	estHz := float64(crossings) / 0.1
	if math.Abs(estHz-440.0) > 15.0 {
		t.Fatalf("estimated demo sine frequency = %.1f Hz, want ~440 Hz", estHz)
	}
	if peak < 7000 || peak > 9000 {
		t.Fatalf("unexpected demo sine peak amplitude = %d (want ~8192)", peak)
	}
}

func TestBroadcaster_DemoAudio0x04_WebSocketAndWebTransport(t *testing.T) {
	b := NewV8Broadcaster(BroadcasterConfig{
		Width:     640,
		Height:    360,
		FPS:       30,
		Codec:     CodecTypeH264,
		DemoAudio: true,
		CapturerFactory: func(w, h, _ int, _ ChromaMode, _ bool) (FrameCapturer, error) {
			return &mockCapturer{w: w, h: h}, nil
		},
		EncoderFactory: func(_ EncoderConfig) (FrameEncoder, error) {
			return &mockEncoder{}, nil
		},
	})
	defer b.Close()

	wtSrv, err := NewWebTransportV8Server(WebTransportV8Config{
		ListenAddr: "127.0.0.1:0",
		Host:       b,
		PacerConfig: PacerConfig{
			FPS: 30,
		},
	})
	if err != nil {
		t.Fatalf("NewWebTransportV8Server failed: %v", err)
	}
	if err := wtSrv.Start(); err != nil {
		t.Fatalf("wtSrv.Start failed: %v", err)
	}
	defer wtSrv.Close()
	b.SetWebTransportServer(wtSrv)

	httpSrv := httptest.NewServer(NewHTTPMux(b, &NoopInputInjector{}, WithWebTransport(wtSrv)))
	defer httpSrv.Close()

	// 1. Verify 0x04 audio frames over WebSocket /ws
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http") + "/ws"
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("/ws dial failed: %v", err)
	}
	defer wsConn.Close()

	_ = wsConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, rawHello, err := wsConn.ReadMessage()
	if err != nil {
		t.Fatalf("read ws hello failed: %v", err)
	}
	var hello HelloMessage
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		t.Fatalf("unmarshal ws hello: %v", err)
	}
	if !hello.Audio {
		t.Fatalf("expected hello.Audio=true, got %+v", hello)
	}

	wsAudioCount := 0
	var lastWSSeq uint32
	deadline := time.Now().Add(2 * time.Second)
	for wsAudioCount < 5 && time.Now().Before(deadline) {
		_ = wsConn.SetReadDeadline(deadline)
		mt, data, err := wsConn.ReadMessage()
		if err != nil {
			t.Fatalf("ws read failed: %v", err)
		}
		if mt != websocket.BinaryMessage || len(data) == 0 || data[0] != WireMagicAudio {
			continue
		}
		hdr, pcm, err := DecodeAudioFrame(data)
		if err != nil {
			t.Fatalf("ws DecodeAudioFrame failed: %v", err)
		}
		if hdr.Codec != AudioCodecPCM16 || hdr.FrameMs != 20 || hdr.SampleRate != 48000 || hdr.Channels != 2 || len(pcm) != AudioDefaultPCMBytes {
			t.Fatalf("unexpected ws audio frame: hdr=%+v pcmLen=%d", hdr, len(pcm))
		}
		if wsAudioCount > 0 && hdr.Seq != lastWSSeq+1 {
			t.Fatalf("ws audio seq non-monotonic: %d after %d", hdr.Seq, lastWSSeq)
		}
		lastWSSeq = hdr.Seq
		wsAudioCount++
	}
	if wsAudioCount < 5 {
		t.Fatalf("expected >= 5 ws 0x04 audio frames, got %d", wsAudioCount)
	}

	// 2. Verify 0x04 audio frames over HTTP/3 WebTransport QUIC unidirectional streams!
	dialer, _, wtConn, err := dialGPUWebTransport(t, wtSrv.URL("127.0.0.1"), wtSrv.CertHashSHA256Base64(), nil)
	if err != nil {
		t.Fatalf("WebTransport dial failed: %v", err)
	}
	defer dialer.Close()
	defer wtConn.CloseWithError(0, "test done")

	wtAudioCount := 0
	wtCtx, wtCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wtCancel()
	for wtAudioCount < 4 {
		uni, err := wtConn.AcceptUniStream(wtCtx)
		if err != nil {
			t.Fatalf("WebTransport AcceptUniStream failed after %d audio frames: %v", wtAudioCount, err)
		}
		buf := make([]byte, AudioWireHeaderLen+AudioDefaultPCMBytes+64)
		total := 0
		for total < len(buf) {
			n, rerr := uni.Read(buf[total:])
			total += n
			if rerr != nil {
				break
			}
		}
		if total > 0 && buf[0] == WireMagicAudio {
			hdr, pcm, err := DecodeAudioFrame(buf[:total])
			if err != nil {
				t.Fatalf("wt DecodeAudioFrame failed: %v", err)
			}
			if hdr.Codec != AudioCodecPCM16 || hdr.FrameMs != 20 || hdr.SampleRate != 48000 || hdr.Channels != 2 || len(pcm) != AudioDefaultPCMBytes {
				t.Fatalf("unexpected wt audio frame: hdr=%+v pcmLen=%d", hdr, len(pcm))
			}
			wtAudioCount++
		}
	}

	// 3. Verify /stats reports audio telemetry cleanly.
	resp, err := http.Get(httpSrv.URL + "/stats")
	if err != nil {
		t.Fatalf("/stats error: %v", err)
	}
	defer resp.Body.Close()
	var st V8Stats
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatalf("/stats decode error: %v", err)
	}
	if !st.AudioEnabled || st.AudioFrames < 5 || st.AudioBackend != "demo-sine-440hz-48k" {
		t.Fatalf("unexpected /stats audio fields: enabled=%v frames=%d backend=%q", st.AudioEnabled, st.AudioFrames, st.AudioBackend)
	}
}
