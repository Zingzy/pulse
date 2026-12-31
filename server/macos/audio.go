package main

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// WireMagicAudio is the canonical Pulse 0x04 binary audio frame magic byte.
	//
	// Canonical 20-byte little-endian header (shared with Linux v8/audio.go):
	//   [0]      magic        = 0x04
	//   [1]      codec        (1 = AudioCodecPCM16, 2 = AudioCodecOpus)
	//   [2]      channels     (u8, e.g. 2)
	//   [3]      frameMs      (u8, e.g. 20)
	//   [4..8]   sampleRate   (u32 LE, e.g. 48000)
	//   [8..12]  seq          (u32 LE, monotonic sequence)
	//   [12..20] serverPtsUs  (u64 LE, monotonic microseconds)
	//   [20..]   payload      (Opus packet when codec=2, Int16 LE interleaved PCM when codec=1)
	WireMagicAudio     byte = 0x04
	AudioWireMagic     byte = WireMagicAudio
	AudioWireHeaderLen      = 20

	AudioCodecPCM16 byte = 1
	AudioCodecOpus  byte = 2

	AudioFlagPCM16 byte = 0x01
	AudioFlagDemo  byte = 0x02

	AudioDefaultSampleRate = 48000
	AudioDefaultChannels   = 2
	AudioDefaultFrameMs    = 20
	AudioDefaultSamplesCh  = AudioDefaultSampleRate * AudioDefaultFrameMs / 1000 // 960
	AudioDefaultPCMBytes   = AudioDefaultSamplesCh * AudioDefaultChannels * 2    // 3840
)

// AudioFrameHeader describes the canonical 20-byte Pulse 0x04 binary audio packet header.
type AudioFrameHeader struct {
	Magic       byte
	Codec       byte
	Channels    uint8
	FrameMs     uint8
	SampleRate  uint32
	Seq         uint32
	ServerPtsUs uint64
}

// EncodeAudioHeader packs a canonical 20-byte 0x04 audio header into dst.
func EncodeAudioHeader(dst []byte, hdr AudioFrameHeader) error {
	if len(dst) < AudioWireHeaderLen {
		return errors.New("v8-audio: header buffer too small")
	}
	if hdr.Codec != AudioCodecPCM16 && hdr.Codec != AudioCodecOpus {
		return errors.New("v8-audio: unsupported audio codec")
	}
	if hdr.Channels == 0 || hdr.Channels > 8 || hdr.FrameMs == 0 || hdr.SampleRate < 8000 || hdr.SampleRate > 384000 {
		return errors.New("v8-audio: invalid audio stream geometry")
	}
	dst[0] = WireMagicAudio
	dst[1] = hdr.Codec
	dst[2] = hdr.Channels
	dst[3] = hdr.FrameMs
	binary.LittleEndian.PutUint32(dst[4:8], hdr.SampleRate)
	binary.LittleEndian.PutUint32(dst[8:12], hdr.Seq)
	binary.LittleEndian.PutUint64(dst[12:20], hdr.ServerPtsUs)
	return nil
}

// EncodeAudioFrame serializes a canonical 20-byte Pulse 0x04 binary audio packet:
// [0x04][codec:u8][ch:u8][frameMs:u8][rate:u32][seq:u32][serverPtsUs:u64][payload...]
func EncodeAudioFrame(hdr AudioFrameHeader, payload []byte) []byte {
	if hdr.Codec == 0 {
		hdr.Codec = AudioCodecPCM16
	}
	if hdr.FrameMs == 0 {
		hdr.FrameMs = AudioDefaultFrameMs
	}
	pkt := make([]byte, AudioWireHeaderLen+len(payload))
	pkt[0] = WireMagicAudio
	pkt[1] = hdr.Codec
	pkt[2] = hdr.Channels
	pkt[3] = hdr.FrameMs
	binary.LittleEndian.PutUint32(pkt[4:8], hdr.SampleRate)
	binary.LittleEndian.PutUint32(pkt[8:12], hdr.Seq)
	binary.LittleEndian.PutUint64(pkt[12:20], hdr.ServerPtsUs)
	if len(payload) > 0 {
		copy(pkt[AudioWireHeaderLen:], payload)
	}
	return pkt
}

// DecodeAudioFrame parses and validates a canonical 20-byte Pulse 0x04 binary audio packet.
func DecodeAudioFrame(pkt []byte) (AudioFrameHeader, []byte, error) {
	if len(pkt) < AudioWireHeaderLen {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: truncated 0x04 packet")
	}
	if pkt[0] != WireMagicAudio {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: unexpected magic byte")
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
	if hdr.Channels == 0 || hdr.Channels > 8 {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: invalid channel count")
	}
	if hdr.FrameMs == 0 {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: invalid frame duration")
	}
	if hdr.SampleRate < 8000 || hdr.SampleRate > 384000 {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: invalid sample rate")
	}
	payload := pkt[AudioWireHeaderLen:]
	if hdr.Codec == AudioCodecPCM16 && len(payload)%int(uint16(hdr.Channels)*2) != 0 {
		return AudioFrameHeader{}, nil, errors.New("v8-audio: misaligned PCM16 payload")
	}
	return hdr, payload, nil
}

// AudioSource produces 20ms Int16 LE interleaved stereo PCM frames for Pulse 0x04 streaming.
type AudioSource interface {
	Start() error
	NextPCM(ctx context.Context) (pcm []byte, tsUs uint64, flags byte, err error)
	Stop() error
	SampleRate() uint32
	Channels() uint16
	Backend() string
}

// DemoAudioSource synthesizes a continuous phase-locked 48 kHz stereo 440 Hz sine wave
// in exact 20ms Int16 LE interleaved PCM frames (960 stereo frames = 3840 bytes) for
// strictly off-screen end-to-end 0x04 audio verification (--demo-audio).
type DemoAudioSource struct {
	mu          sync.Mutex
	sampleRate  uint32
	channels    uint16
	freqHz      float64
	amplitude   float64
	frameDur    time.Duration
	samplesPerF int
	phase       float64
	startedAt   time.Time
	ticker      *time.Ticker
	stopped     atomic.Bool
}

// NewDemoAudioSource creates a 48 kHz stereo 440 Hz sine wave audio generator.
func NewDemoAudioSource() *DemoAudioSource {
	return &DemoAudioSource{
		sampleRate:  AudioDefaultSampleRate,
		channels:    AudioDefaultChannels,
		freqHz:      440.0,
		amplitude:   0.25, // -12 dBFS clean sine wave (no clipping)
		frameDur:    time.Duration(AudioDefaultFrameMs) * time.Millisecond,
		samplesPerF: AudioDefaultSamplesCh,
	}
}

func (d *DemoAudioSource) Start() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stopped.Store(false)
	d.startedAt = time.Now()
	if d.ticker == nil {
		d.ticker = time.NewTicker(d.frameDur)
	}
	return nil
}

func (d *DemoAudioSource) NextPCM(ctx context.Context) ([]byte, uint64, byte, error) {
	if d.stopped.Load() {
		return nil, 0, 0, ErrEncoderClosed
	}
	d.mu.Lock()
	tk := d.ticker
	if tk == nil {
		tk = time.NewTicker(d.frameDur)
		d.ticker = tk
		d.startedAt = time.Now()
	}
	d.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, 0, 0, ctx.Err()
	case now := <-tk.C:
		if d.stopped.Load() {
			return nil, 0, 0, ErrEncoderClosed
		}
		d.mu.Lock()
		pcm := d.renderFrameLocked()
		tsUs := uint64(0)
		if !d.startedAt.IsZero() && now.After(d.startedAt) {
			tsUs = uint64(now.Sub(d.startedAt).Microseconds())
		}
		d.mu.Unlock()
		return pcm, tsUs, AudioFlagPCM16 | AudioFlagDemo, nil
	}
}

func (d *DemoAudioSource) renderFrameLocked() []byte {
	n := d.samplesPerF
	ch := int(d.channels)
	pcm := make([]byte, n*ch*2)
	phaseInc := 2.0 * math.Pi * d.freqHz / float64(d.sampleRate)
	scale := d.amplitude * 32767.0
	off := 0
	for i := 0; i < n; i++ {
		s := math.Sin(d.phase)
		d.phase += phaseInc
		if d.phase >= 2.0*math.Pi {
			d.phase -= 2.0 * math.Pi
		}
		v := int16(math.Round(s * scale))
		for c := 0; c < ch; c++ {
			binary.LittleEndian.PutUint16(pcm[off:off+2], uint16(v))
			off += 2
		}
	}
	return pcm
}

func (d *DemoAudioSource) Stop() error {
	d.stopped.Store(true)
	d.mu.Lock()
	if d.ticker != nil {
		d.ticker.Stop()
		d.ticker = nil
	}
	d.mu.Unlock()
	return nil
}

func (d *DemoAudioSource) SampleRate() uint32 { return d.sampleRate }
func (d *DemoAudioSource) Channels() uint16   { return d.channels }
func (d *DemoAudioSource) Backend() string    { return "demo-sine-440hz-48k" }
