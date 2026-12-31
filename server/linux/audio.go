package main

import (
	"encoding/binary"
	"errors"
	"io"
	"log"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// AudioWireMagic is the 0x04 wire magic byte for lip-synced Pulse audio frames.
	AudioWireMagic byte = 0x04

	// AudioWireHeaderLen is the compact 20-byte audio frame header:
	//   [0]     magic (1 = 0x04)
	//   [1]     codec (1 = PCM16LE, 2 = Opus)
	//   [2]     channels (1, default 2)
	//   [3]     frame_ms (1, default 20)
	//   [4:8]   sample_rate (4 LE, default 48000)
	//   [8:12]  seq (4 LE, monotonic sequence)
	//   [12:20] server_pts_us (8 LE, synced to video V8FrameHeader.ServerPtsUs)
	AudioWireHeaderLen = 20

	AudioCodecPCM16 byte = 1
	AudioCodecOpus  byte = 2

	AudioDefaultSampleRate        = 48000
	AudioDefaultChannels          = 2
	AudioDefaultFrameMs           = 20
	AudioDefaultSamplesPerChannel = (AudioDefaultSampleRate * AudioDefaultFrameMs) / 1000 // 960
	AudioDefaultPCM16FrameBytes   = AudioDefaultSamplesPerChannel * AudioDefaultChannels * 2

	AudioDefaultSilencePeakThreshold  int32   = 12
	AudioDefaultSilenceRMSThreshold   float64 = 4.0
	AudioDefaultSilenceHangoverFrames int     = 5
)

// ErrAudioUnavailable indicates PulseAudio/PipeWire capture is unavailable on this host.
var ErrAudioUnavailable = errors.New("v8-audio: audio capture source unavailable")

// AudioFrameHeader holds the 20-byte 0x04 Pulse audio frame header.
type AudioFrameHeader struct {
	Magic       byte
	Codec       byte
	Channels    uint8
	FrameMs     uint8
	SampleRate  uint32
	Seq         uint32
	ServerPtsUs uint64
}

// EncodeAudioHeader packs a 20-byte 0x04 audio header into dst.
func EncodeAudioHeader(dst []byte, hdr AudioFrameHeader) error {
	if len(dst) < AudioWireHeaderLen {
		return errors.New("v8-audio: header buffer too small")
	}
	if hdr.Codec != AudioCodecPCM16 && hdr.Codec != AudioCodecOpus {
		return errors.New("v8-audio: unsupported audio codec")
	}
	if hdr.Channels == 0 || hdr.FrameMs == 0 || hdr.SampleRate == 0 {
		return errors.New("v8-audio: invalid audio stream geometry")
	}
	dst[0] = AudioWireMagic
	dst[1] = hdr.Codec
	dst[2] = hdr.Channels
	dst[3] = hdr.FrameMs
	binary.LittleEndian.PutUint32(dst[4:8], hdr.SampleRate)
	binary.LittleEndian.PutUint32(dst[8:12], hdr.Seq)
	binary.LittleEndian.PutUint64(dst[12:20], hdr.ServerPtsUs)
	return nil
}

// EncodeAudioFrame builds a complete 0x04 binary audio packet (20-byte header + payload).
func EncodeAudioFrame(hdr AudioFrameHeader, payload []byte) ([]byte, error) {
	hdr.Magic = AudioWireMagic
	pkt := make([]byte, AudioWireHeaderLen+len(payload))
	if err := EncodeAudioHeader(pkt[:AudioWireHeaderLen], hdr); err != nil {
		return nil, err
	}
	copy(pkt[AudioWireHeaderLen:], payload)
	return pkt, nil
}

// DecodeAudioHeader parses a 0x04 audio packet and returns its header and payload slice.
func DecodeAudioHeader(pkt []byte) (AudioFrameHeader, []byte, error) {
	if len(pkt) < AudioWireHeaderLen {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: truncated 0x04 audio frame")
	}
	if pkt[0] != AudioWireMagic {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: unexpected audio magic byte")
	}
	hdr := AudioFrameHeader{
		Magic:       pkt[0],
		Codec:       pkt[1],
		Channels:    pkt[2],
		FrameMs:     pkt[3],
		SampleRate:  binary.LittleEndian.Uint32(pkt[4:8]),
		Seq:         binary.LittleEndian.Uint32(pkt[8:12]),
		ServerPtsUs: binary.LittleEndian.Uint64(pkt[12:20]),
	}
	if hdr.Codec != AudioCodecPCM16 && hdr.Codec != AudioCodecOpus {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: unknown codec id")
	}
	if hdr.Channels == 0 || hdr.FrameMs == 0 || hdr.SampleRate == 0 {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: invalid header parameters")
	}
	return hdr, pkt[AudioWireHeaderLen:], nil
}

// AnalyzePCM16Energy computes peak absolute sample amplitude and RMS level of interleaved
// signed 16-bit little-endian PCM samples with zero allocations.
func AnalyzePCM16Energy(pcm []byte) (peak int32, rms float64) {
	nSamples := len(pcm) / 2
	if nSamples == 0 {
		return 0, 0
	}
	var sumSq float64
	for i := 0; i < nSamples; i++ {
		off := i * 2
		s := int16(binary.LittleEndian.Uint16(pcm[off : off+2]))
		v := int32(s)
		if v < 0 {
			v = -v
		}
		if v > peak {
			peak = v
		}
		fv := float64(s)
		sumSq += fv * fv
	}
	return peak, math.Sqrt(sumSq / float64(nSamples))
}

// AudioSink receives framed 0x04 audio packets (e.g. WebTransportV8Session).
type AudioSink interface {
	SendAudioFrame(packet []byte)
}

// AudioPayloadEncoder optionally transcodes raw PCM16LE frames into Opus packets (`codec=2`).
// When nil, DesktopAudioBroadcaster emits raw PCM16LE (`codec=1`).
type AudioPayloadEncoder func(pcm16 []byte) (codec byte, payload []byte, err error)

// AudioSource yields raw interleaved s16le PCM frames of exactly frameBytes each.
type AudioSource interface {
	ReadFrame(dst []byte) (int, error)
	Close() error
	Name() string
}

// AudioConfig configures DesktopAudioBroadcaster.
type AudioConfig struct {
	SampleRate            int
	Channels              int
	FrameMs               int
	Device                string
	ParecPath             string
	Source                AudioSource
	PTSFunc               func() uint64
	Encoder               AudioPayloadEncoder
	SilencePeakThreshold  int32
	SilenceRMSThreshold   float64
	SilenceHangoverFrames int // 0 uses default (5); negative disables hangover (0 frames)
	DisableVAD            bool
}

// AudioBroadcasterStats reports live telemetry for DesktopAudioBroadcaster.
type AudioBroadcasterStats struct {
	Available        bool   `json:"available"`
	Running          bool   `json:"running"`
	Source           string `json:"source"`
	UnavailableCause string `json:"unavailable_cause,omitempty"`
	Codec            uint8  `json:"codec"`
	SampleRate       uint32 `json:"sample_rate"`
	Channels         uint8  `json:"channels"`
	FrameMs          uint8  `json:"frame_ms"`
	FramesCaptured   uint64 `json:"frames_captured"`
	FramesSent       uint64 `json:"frames_sent"`
	FramesSuppressed uint64 `json:"frames_suppressed"`
	BytesSent        uint64 `json:"bytes_sent"`
	Seq              uint32 `json:"seq"`
	LastPtsUs        uint64 `json:"last_pts_us"`
	Subscribers      int    `json:"subscribers"`
}

// GeneratePCM16SineFrame generates one interleaved s16le sine frame at the given frequency
// and frame index (phase-continuous across consecutive frameIndex values).
func GeneratePCM16SineFrame(
	freqHz float64,
	amplitude int16,
	sampleRate, channels, frameMs int,
	frameIndex int,
) []byte {
	if sampleRate <= 0 {
		sampleRate = AudioDefaultSampleRate
	}
	if channels <= 0 {
		channels = AudioDefaultChannels
	}
	if frameMs <= 0 {
		frameMs = AudioDefaultFrameMs
	}
	samplesPerCh := (sampleRate * frameMs) / 1000
	buf := make([]byte, samplesPerCh*channels*2)
	baseSample := frameIndex * samplesPerCh
	twoPiF := 2.0 * math.Pi * freqHz / float64(sampleRate)
	amp := float64(amplitude)
	for i := 0; i < samplesPerCh; i++ {
		val := int16(math.Round(amp * math.Sin(twoPiF*float64(baseSample+i))))
		u := uint16(val)
		for ch := 0; ch < channels; ch++ {
			off := (i*channels + ch) * 2
			binary.LittleEndian.PutUint16(buf[off:off+2], u)
		}
	}
	return buf
}

// GeneratePCM16SilenceFrame generates one all-zero interleaved s16le silence frame.
func GeneratePCM16SilenceFrame(sampleRate, channels, frameMs int) []byte {
	if sampleRate <= 0 {
		sampleRate = AudioDefaultSampleRate
	}
	if channels <= 0 {
		channels = AudioDefaultChannels
	}
	if frameMs <= 0 {
		frameMs = AudioDefaultFrameMs
	}
	samplesPerCh := (sampleRate * frameMs) / 1000
	return make([]byte, samplesPerCh*channels*2)
}

// SyntheticAudioSource produces deterministic sine-wave or silent PCM16 frames for tests.
type SyntheticAudioSource struct {
	freqHz     float64
	amplitude  int16
	sampleRate int
	channels   int
	frameMs    int
	maxFrames  int
	realTime   bool

	mu        sync.Mutex
	frameIdx  int
	closed    bool
	closeCh   chan struct{}
	closeOnce sync.Once
}

// NewSineToneAudioSource creates a deterministic phase-continuous PCM16 sine tone source.
func NewSineToneAudioSource(
	freqHz float64,
	amplitude int16,
	sampleRate, channels, frameMs int,
	maxFrames int,
	realTime bool,
) *SyntheticAudioSource {
	if sampleRate <= 0 {
		sampleRate = AudioDefaultSampleRate
	}
	if channels <= 0 {
		channels = AudioDefaultChannels
	}
	if frameMs <= 0 {
		frameMs = AudioDefaultFrameMs
	}
	return &SyntheticAudioSource{
		freqHz:     freqHz,
		amplitude:  amplitude,
		sampleRate: sampleRate,
		channels:   channels,
		frameMs:    frameMs,
		maxFrames:  maxFrames,
		realTime:   realTime,
		closeCh:    make(chan struct{}),
	}
}

// NewSilenceAudioSource creates a deterministic silent PCM16 source for VAD verification.
func NewSilenceAudioSource(sampleRate, channels, frameMs, maxFrames int, realTime bool) *SyntheticAudioSource {
	return NewSineToneAudioSource(0, 0, sampleRate, channels, frameMs, maxFrames, realTime)
}

func (s *SyntheticAudioSource) Name() string {
	if s.amplitude == 0 {
		return "synthetic-silence"
	}
	return "synthetic-tone"
}

func (s *SyntheticAudioSource) ReadFrame(dst []byte) (int, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, io.EOF
	}
	if s.maxFrames > 0 && s.frameIdx >= s.maxFrames {
		s.mu.Unlock()
		return 0, io.EOF
	}
	idx := s.frameIdx
	s.frameIdx++
	s.mu.Unlock()

	if s.realTime && idx > 0 {
		timer := time.NewTimer(time.Duration(s.frameMs) * time.Millisecond)
		select {
		case <-timer.C:
		case <-s.closeCh:
			timer.Stop()
			return 0, io.EOF
		}
	}

	var frame []byte
	if s.amplitude == 0 || s.freqHz == 0 {
		frame = GeneratePCM16SilenceFrame(s.sampleRate, s.channels, s.frameMs)
	} else {
		frame = GeneratePCM16SineFrame(s.freqHz, s.amplitude, s.sampleRate, s.channels, s.frameMs, idx)
	}
	return copy(dst, frame), nil
}

func (s *SyntheticAudioSource) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		close(s.closeCh)
	})
	return nil
}

// PatternAudioSource emits a fixed sequence of PCM16 frames for deterministic unit tests.
type PatternAudioSource struct {
	frames    [][]byte
	frameMs   int
	realTime  bool
	mu        sync.Mutex
	idx       int
	closed    bool
	closeCh   chan struct{}
	closeOnce sync.Once
}

// NewPatternAudioSource creates a deterministic source yielding frames in order until io.EOF.
func NewPatternAudioSource(frames [][]byte, frameMs int, realTime bool) *PatternAudioSource {
	if frameMs <= 0 {
		frameMs = AudioDefaultFrameMs
	}
	cp := make([][]byte, len(frames))
	for i, f := range frames {
		b := make([]byte, len(f))
		copy(b, f)
		cp[i] = b
	}
	return &PatternAudioSource{
		frames:   cp,
		frameMs:  frameMs,
		realTime: realTime,
		closeCh:  make(chan struct{}),
	}
}

func (p *PatternAudioSource) Name() string { return "synthetic-pattern" }

func (p *PatternAudioSource) ReadFrame(dst []byte) (int, error) {
	p.mu.Lock()
	if p.closed || p.idx >= len(p.frames) {
		p.mu.Unlock()
		return 0, io.EOF
	}
	cur := p.frames[p.idx]
	idx := p.idx
	p.idx++
	p.mu.Unlock()

	if p.realTime && idx > 0 {
		timer := time.NewTimer(time.Duration(p.frameMs) * time.Millisecond)
		select {
		case <-timer.C:
		case <-p.closeCh:
			timer.Stop()
			return 0, io.EOF
		}
	}
	return copy(dst, cur), nil
}

func (p *PatternAudioSource) Close() error {
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()
		close(p.closeCh)
	})
	return nil
}

type parecAudioSource struct {
	cmd       *exec.Cmd
	stdout    io.ReadCloser
	device    string
	closeOnce sync.Once
	waitDone  chan struct{}
}

func detectDefaultMonitorDevice() string {
	pactl, err := exec.LookPath("pactl")
	if err != nil {
		return ""
	}
	out, err := exec.Command(pactl, "get-default-sink").Output()
	if err != nil {
		return ""
	}
	sink := strings.TrimSpace(string(out))
	if sink == "" || sink == "@DEFAULT_SINK@" {
		return ""
	}
	if strings.HasSuffix(sink, ".monitor") {
		return sink
	}
	return sink + ".monitor"
}

func startParecAudioSource(
	parecPath string,
	device string,
	sampleRate, channels, frameMs int,
) (*parecAudioSource, error) {
	if strings.EqualFold(strings.TrimSpace(parecPath), "none") {
		return nil, ErrAudioUnavailable
	}
	bin := strings.TrimSpace(parecPath)
	if bin == "" {
		var err error
		bin, err = exec.LookPath("parec")
		if err != nil {
			return nil, ErrAudioUnavailable
		}
	}

	dev := strings.TrimSpace(device)
	if dev == "" {
		dev = detectDefaultMonitorDevice()
	}

	args := []string{
		"--format=s16le",
		"--rate=" + strconv.Itoa(sampleRate),
		"--channels=" + strconv.Itoa(channels),
		"--latency-msec=" + strconv.Itoa(frameMs),
	}
	if dev != "" {
		args = append(args, "--device="+dev)
	}

	cmd := exec.Command(bin, args...)
	cmd.Stderr = io.Discard
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()

	return &parecAudioSource{
		cmd:      cmd,
		stdout:   stdout,
		device:   dev,
		waitDone: waitDone,
	}, nil
}

func (p *parecAudioSource) Name() string {
	if p.device != "" {
		return "parec:" + p.device
	}
	return "parec"
}

func (p *parecAudioSource) ReadFrame(dst []byte) (int, error) {
	return io.ReadFull(p.stdout, dst)
}

func (p *parecAudioSource) Close() error {
	p.closeOnce.Do(func() {
		if p.cmd != nil && p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		if p.stdout != nil {
			_ = p.stdout.Close()
		}
		if p.waitDone != nil {
			select {
			case <-p.waitDone:
			case <-time.After(500 * time.Millisecond):
			}
		}
	})
	return nil
}

// DesktopAudioBroadcaster captures 48 kHz stereo 20 ms frames (960 samples/ch) from PulseAudio/
// PipeWire (`parec`) or an injected synthetic test source, suppresses silence to 0 B/s via VAD,
// frames voiced payloads with the 20-byte 0x04 lip-synced header, and fans them out to viewers.
// If no audio daemon or monitor sink exists, it degrades cleanly to a 0% CPU silent no-op.
type DesktopAudioBroadcaster struct {
	sampleRate int
	channels   int
	frameMs    int
	frameBytes int
	device     string
	parecPath  string
	ptsFn      func() uint64
	encoder    AudioPayloadEncoder
	startedAt  time.Time

	vadMu            sync.Mutex
	disableVAD       bool
	peakThreshold    int32
	rmsThreshold     float64
	hangoverLimit    int
	hangoverRem      int
	everDetectedTone bool

	mu               sync.Mutex
	source           AudioSource
	sourceName       string
	unavailableCause string
	available        bool
	running          bool
	closed           bool
	closeFn          func()
	sinks            map[uint64]AudioSink
	stopCh           chan struct{}
	doneCh           chan struct{}

	codecUsed        atomic.Uint32
	seq              atomic.Uint32
	lastPtsUs        atomic.Uint64
	framesCaptured   atomic.Uint64
	framesSent       atomic.Uint64
	framesSuppressed atomic.Uint64
	bytesSent        atomic.Uint64
}

// NewDesktopAudioBroadcaster constructs a low-latency desktop audio broadcaster.
func NewDesktopAudioBroadcaster(cfg AudioConfig) *DesktopAudioBroadcaster {
	sr := cfg.SampleRate
	if sr <= 0 {
		sr = AudioDefaultSampleRate
	}
	ch := cfg.Channels
	if ch <= 0 {
		ch = AudioDefaultChannels
	}
	fms := cfg.FrameMs
	if fms <= 0 {
		fms = AudioDefaultFrameMs
	}
	samplesPerCh := (sr * fms) / 1000
	if samplesPerCh <= 0 {
		samplesPerCh = AudioDefaultSamplesPerChannel
	}
	peakThresh := cfg.SilencePeakThreshold
	if peakThresh <= 0 {
		peakThresh = AudioDefaultSilencePeakThreshold
	}
	rmsThresh := cfg.SilenceRMSThreshold
	if rmsThresh <= 0 {
		rmsThresh = AudioDefaultSilenceRMSThreshold
	}
	hangover := cfg.SilenceHangoverFrames
	if hangover == 0 {
		hangover = AudioDefaultSilenceHangoverFrames
	} else if hangover < 0 {
		hangover = 0
	}

	b := &DesktopAudioBroadcaster{
		sampleRate:    sr,
		channels:      ch,
		frameMs:       fms,
		frameBytes:    samplesPerCh * ch * 2,
		device:        cfg.Device,
		parecPath:     cfg.ParecPath,
		ptsFn:         cfg.PTSFunc,
		encoder:       cfg.Encoder,
		startedAt:     time.Now(),
		disableVAD:    cfg.DisableVAD,
		peakThreshold: peakThresh,
		rmsThreshold:  rmsThresh,
		hangoverLimit: hangover,
		source:        cfg.Source,
		sourceName:    "none",
		sinks:         make(map[uint64]AudioSink),
	}
	if cfg.Encoder != nil {
		b.codecUsed.Store(uint32(AudioCodecOpus))
	} else {
		b.codecUsed.Store(uint32(AudioCodecPCM16))
	}
	if cfg.Source != nil {
		b.sourceName = cfg.Source.Name()
		b.available = true
	}
	return b
}

// FrameBytes returns the exact PCM16LE byte count of one captured frame (default 3840 B).
func (b *DesktopAudioBroadcaster) FrameBytes() int {
	return b.frameBytes
}

// SetSilenceThresholds tunes the voice-activity detector thresholds at runtime.
func (b *DesktopAudioBroadcaster) SetSilenceThresholds(peak int32, rms float64, hangoverFrames int) {
	b.vadMu.Lock()
	if peak >= 0 {
		b.peakThreshold = peak
	}
	if rms >= 0 {
		b.rmsThreshold = rms
	}
	if hangoverFrames < 0 {
		hangoverFrames = 0
	}
	b.hangoverLimit = hangoverFrames
	b.vadMu.Unlock()
}

// Subscribe attaches an AudioSink to receive voiced 0x04 audio frames.
func (b *DesktopAudioBroadcaster) Subscribe(clientID uint64, sink AudioSink) {
	if sink == nil {
		return
	}
	b.mu.Lock()
	b.sinks[clientID] = sink
	b.mu.Unlock()
}

// Unsubscribe detaches clientID from audio fan-out.
func (b *DesktopAudioBroadcaster) Unsubscribe(clientID uint64) {
	b.mu.Lock()
	delete(b.sinks, clientID)
	b.mu.Unlock()
}

// SubscriberCount returns the number of active audio subscribers.
func (b *DesktopAudioBroadcaster) SubscriberCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sinks)
}

func (b *DesktopAudioBroadcaster) nowPtsUs() uint64 {
	if b.ptsFn != nil {
		return b.ptsFn()
	}
	d := time.Since(b.startedAt)
	if d < 0 {
		return 0
	}
	return uint64(d.Microseconds())
}

// Start begins capturing audio in a background goroutine. If no PulseAudio/PipeWire daemon or
// monitor sink is available, Start returns false and remains a 0% CPU silent no-op.
func (b *DesktopAudioBroadcaster) Start() bool {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	if b.running {
		b.mu.Unlock()
		return true
	}

	src := b.source
	if src == nil {
		ps, err := startParecAudioSource(b.parecPath, b.device, b.sampleRate, b.channels, b.frameMs)
		if err != nil {
			b.available = false
			b.running = false
			b.sourceName = "none"
			b.unavailableCause = err.Error()
			b.mu.Unlock()
			log.Printf("v8-audio: no PulseAudio/PipeWire capture available (%v); running as 0%% CPU silent no-op", err)
			return false
		}
		src = ps
		b.source = src
	}

	b.available = true
	b.running = true
	b.sourceName = src.Name()
	b.unavailableCause = ""
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	b.stopCh = stopCh
	b.doneCh = doneCh
	b.mu.Unlock()

	go b.captureLoop(src, stopCh, doneCh)
	return true
}

func (b *DesktopAudioBroadcaster) captureLoop(src AudioSource, stopCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)
	defer func() {
		b.mu.Lock()
		b.running = false
		b.mu.Unlock()
	}()

	buf := make([]byte, b.frameBytes)
	for {
		select {
		case <-stopCh:
			return
		default:
		}

		n, err := src.ReadFrame(buf)
		if err != nil {
			b.mu.Lock()
			wasClosed := b.closed
			if !wasClosed && b.framesCaptured.Load() == 0 {
				b.available = false
				b.unavailableCause = err.Error()
			}
			b.mu.Unlock()
			if !wasClosed && !errors.Is(err, io.EOF) {
				log.Printf("v8-audio: capture source %s stopped (%v); entering 0%% CPU silent no-op", src.Name(), err)
			}
			return
		}
		if n < b.frameBytes {
			continue
		}
		b.IngestPCM16Frame(buf[:n], b.nowPtsUs())
	}
}

func (b *DesktopAudioBroadcaster) shouldTransmitPCM16(pcm []byte) bool {
	b.vadMu.Lock()
	if b.disableVAD {
		b.vadMu.Unlock()
		return true
	}
	peakThresh := b.peakThreshold
	rmsThresh := b.rmsThreshold
	hangoverLimit := b.hangoverLimit
	b.vadMu.Unlock()

	peak, rms := AnalyzePCM16Energy(pcm)
	active := peak >= peakThresh || rms >= rmsThresh

	b.vadMu.Lock()
	defer b.vadMu.Unlock()
	if active {
		b.everDetectedTone = true
		b.hangoverRem = hangoverLimit
		return true
	}
	if b.everDetectedTone && b.hangoverRem > 0 {
		b.hangoverRem--
		return true
	}
	return false
}

// IngestPCM16Frame processes one raw interleaved s16le PCM frame through VAD silence suppression,
// optional Opus encoding, 0x04 framing with lip-synced server_pts_us, and subscriber fan-out.
// Returns (nil, false) when suppressed by VAD (0 B/s on desktop silence).
func (b *DesktopAudioBroadcaster) IngestPCM16Frame(pcm []byte, ptsUs uint64) ([]byte, bool) {
	if len(pcm) == 0 {
		return nil, false
	}
	b.framesCaptured.Add(1)

	if !b.shouldTransmitPCM16(pcm) {
		b.framesSuppressed.Add(1)
		return nil, false
	}

	codec := AudioCodecPCM16
	payload := pcm
	if b.encoder != nil {
		encCodec, encPayload, err := b.encoder(pcm)
		if err != nil {
			log.Printf("v8-audio: payload encoder error (falling back to PCM16): %v", err)
		} else if len(encPayload) > 0 {
			codec = encCodec
			payload = encPayload
		}
	}
	b.codecUsed.Store(uint32(codec))

	seq := b.seq.Add(1)
	b.lastPtsUs.Store(ptsUs)

	hdr := AudioFrameHeader{
		Magic:       AudioWireMagic,
		Codec:       codec,
		Channels:    uint8(b.channels),
		FrameMs:     uint8(b.frameMs),
		SampleRate:  uint32(b.sampleRate),
		Seq:         seq,
		ServerPtsUs: ptsUs,
	}
	pkt, err := EncodeAudioFrame(hdr, payload)
	if err != nil {
		return nil, false
	}

	b.framesSent.Add(1)
	b.bytesSent.Add(uint64(len(pkt)))

	b.mu.Lock()
	if len(b.sinks) == 0 {
		b.mu.Unlock()
		return pkt, true
	}
	targets := make([]AudioSink, 0, len(b.sinks))
	for _, s := range b.sinks {
		targets = append(targets, s)
	}
	b.mu.Unlock()

	for _, s := range targets {
		s.SendAudioFrame(pkt)
	}
	return pkt, true
}

// SetOnClose registers a cleanup hook invoked once when Close runs.
func (b *DesktopAudioBroadcaster) SetOnClose(fn func()) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closeFn = fn
	b.mu.Unlock()
}

// Close stops audio capture and releases the underlying source cleanly.
func (b *DesktopAudioBroadcaster) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	stopCh := b.stopCh
	doneCh := b.doneCh
	src := b.source
	closeFn := b.closeFn
	b.closeFn = nil
	b.mu.Unlock()

	if stopCh != nil {
		close(stopCh)
	}
	if src != nil {
		_ = src.Close()
	}
	if doneCh != nil {
		<-doneCh
	}
	if closeFn != nil {
		closeFn()
	}
}

// Stats returns a thread-safe snapshot of audio capture, VAD, and fan-out counters.
func (b *DesktopAudioBroadcaster) Stats() AudioBroadcasterStats {
	b.mu.Lock()
	avail := b.available
	running := b.running
	srcName := b.sourceName
	cause := b.unavailableCause
	subs := len(b.sinks)
	b.mu.Unlock()

	return AudioBroadcasterStats{
		Available:        avail,
		Running:          running,
		Source:           srcName,
		UnavailableCause: cause,
		Codec:            uint8(b.codecUsed.Load()),
		SampleRate:       uint32(b.sampleRate),
		Channels:         uint8(b.channels),
		FrameMs:          uint8(b.frameMs),
		FramesCaptured:   b.framesCaptured.Load(),
		FramesSent:       b.framesSent.Load(),
		FramesSuppressed: b.framesSuppressed.Load(),
		BytesSent:        b.bytesSent.Load(),
		Seq:              b.seq.Load(),
		LastPtsUs:        b.lastPtsUs.Load(),
		Subscribers:      subs,
	}
}
