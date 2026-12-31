//go:build cgo && (linux || darwin)

package main

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

typedef struct OpusEncoder OpusEncoder;
typedef OpusEncoder* (*opus_encoder_create_fn)(int32_t fs, int channels, int application, int *error);
typedef void (*opus_encoder_destroy_fn)(OpusEncoder *st);
typedef int32_t (*opus_encode_fn)(OpusEncoder *st, const int16_t *pcm, int frame_size, unsigned char *data, int32_t max_data_bytes);
typedef int (*opus_encoder_ctl_fn)(OpusEncoder *st, int request, ...);

static const int PULSE_OPUS_APP_LOWDELAY = 2051;
static const int PULSE_OPUS_SET_BITRATE  = 4002;
static const int PULSE_OPUS_SET_COMPLEXITY = 4010;

typedef struct PulseOpusHandle {
	void *lib;
	OpusEncoder *enc;
	opus_encoder_destroy_fn destroy_fn;
	opus_encode_fn encode_fn;
	int sample_rate;
	int channels;
} PulseOpusHandle;

static PulseOpusHandle *pulse_opus_open(int sample_rate, int channels, int bitrate_bps) {
	static const char *candidates[] = {
#if defined(__APPLE__)
		"/opt/homebrew/lib/libopus.dylib",
		"/usr/local/lib/libopus.dylib",
		"libopus.0.dylib",
		"libopus.dylib",
#else
		"libopus.so.0",
		"libopus.so",
		"/usr/lib/x86_64-linux-gnu/libopus.so.0",
		"/usr/lib/aarch64-linux-gnu/libopus.so.0",
#endif
		NULL
	};

	void *lib = NULL;
	for (int i = 0; candidates[i] != NULL; i++) {
		lib = dlopen(candidates[i], RTLD_NOW | RTLD_LOCAL);
		if (lib != NULL) break;
	}
	if (!lib) return NULL;

	opus_encoder_create_fn create_fn = (opus_encoder_create_fn)dlsym(lib, "opus_encoder_create");
	opus_encoder_destroy_fn destroy_fn = (opus_encoder_destroy_fn)dlsym(lib, "opus_encoder_destroy");
	opus_encode_fn encode_fn = (opus_encode_fn)dlsym(lib, "opus_encode");
	opus_encoder_ctl_fn ctl_fn = (opus_encoder_ctl_fn)dlsym(lib, "opus_encoder_ctl");
	if (!create_fn || !destroy_fn || !encode_fn) {
		dlclose(lib);
		return NULL;
	}

	int err = 0;
	OpusEncoder *enc = create_fn((int32_t)sample_rate, channels, PULSE_OPUS_APP_LOWDELAY, &err);
	if (!enc || err != 0) {
		dlclose(lib);
		return NULL;
	}
	if (ctl_fn) {
		if (bitrate_bps > 0) {
			(void)ctl_fn(enc, PULSE_OPUS_SET_BITRATE, (int32_t)bitrate_bps);
		}
		(void)ctl_fn(enc, PULSE_OPUS_SET_COMPLEXITY, (int32_t)5);
	}

	PulseOpusHandle *h = (PulseOpusHandle *)calloc(1, sizeof(PulseOpusHandle));
	if (!h) {
		destroy_fn(enc);
		dlclose(lib);
		return NULL;
	}
	h->lib = lib;
	h->enc = enc;
	h->destroy_fn = destroy_fn;
	h->encode_fn = encode_fn;
	h->sample_rate = sample_rate;
	h->channels = channels;
	return h;
}

static int pulse_opus_encode(
	PulseOpusHandle *h,
	const void *pcm16,
	int frame_samples_per_ch,
	unsigned char *out,
	int out_cap
) {
	if (!h || !h->enc || !h->encode_fn || !pcm16 || !out || frame_samples_per_ch <= 0 || out_cap <= 0) {
		return -1;
	}
	return (int)h->encode_fn(h->enc, (const int16_t *)pcm16, frame_samples_per_ch, out, (int32_t)out_cap);
}

static void pulse_opus_close(PulseOpusHandle *h) {
	if (!h) return;
	if (h->enc && h->destroy_fn) {
		h->destroy_fn(h->enc);
	}
	if (h->lib) {
		dlclose(h->lib);
	}
	free(h);
}
*/
import "C"

import (
	"errors"
	"sync"
	"unsafe"
)

const OpusDefaultBitrateBps = 96000

// DynamicOpusEncoder wraps runtime-loaded libopus (via dlopen) with zero build-time
// libopus-dev dependency, compressing 1.536 Mbps PCM16LE stereo to ~96 kbps Opus.
type DynamicOpusEncoder struct {
	mu         sync.Mutex
	h          *C.PulseOpusHandle
	sampleRate int
	channels   int
	outBuf     []byte
}

// TryOpenDynamicOpusEncoder dynamically loads libopus and returns a ready encoder,
// or (nil, err) when libopus is not installed on the host.
func TryOpenDynamicOpusEncoder(sampleRate, channels, bitrateBps int) (*DynamicOpusEncoder, error) {
	if sampleRate <= 0 {
		sampleRate = AudioDefaultSampleRate
	}
	if channels <= 0 {
		channels = AudioDefaultChannels
	}
	if bitrateBps <= 0 {
		bitrateBps = OpusDefaultBitrateBps
	}
	h := C.pulse_opus_open(C.int(sampleRate), C.int(channels), C.int(bitrateBps))
	if h == nil {
		return nil, errors.New("v8-audio: libopus unavailable via dlopen")
	}
	return &DynamicOpusEncoder{
		h:          h,
		sampleRate: sampleRate,
		channels:   channels,
		outBuf:     make([]byte, 4000),
	}, nil
}

// Encode implements AudioPayloadEncoder for DesktopAudioBroadcaster.
func (e *DynamicOpusEncoder) Encode(pcm16 []byte) (byte, []byte, error) {
	if e == nil {
		return AudioCodecPCM16, pcm16, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.h == nil {
		return AudioCodecPCM16, nil, errors.New("v8-audio: opus encoder closed")
	}
	bytesPerSampleFrame := e.channels * 2
	if len(pcm16) == 0 || bytesPerSampleFrame <= 0 || len(pcm16)%bytesPerSampleFrame != 0 {
		return AudioCodecPCM16, nil, errors.New("v8-audio: invalid PCM16 frame size")
	}
	samplesPerCh := len(pcm16) / bytesPerSampleFrame
	n := int(C.pulse_opus_encode(
		e.h,
		unsafe.Pointer(&pcm16[0]),
		C.int(samplesPerCh),
		(*C.uchar)(unsafe.Pointer(&e.outBuf[0])),
		C.int(len(e.outBuf)),
	))
	if n <= 0 {
		return AudioCodecPCM16, nil, errors.New("v8-audio: opus_encode failed")
	}
	cp := make([]byte, n)
	copy(cp, e.outBuf[:n])
	return AudioCodecOpus, cp, nil
}

// Close releases the libopus encoder and dlopen handle.
func (e *DynamicOpusEncoder) Close() error {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	h := e.h
	e.h = nil
	e.mu.Unlock()
	if h != nil {
		C.pulse_opus_close(h)
	}
	return nil
}
