//go:build !darwin || !cgo

package main

import "errors"

const OpusDefaultBitrateBps = 96000

// DynamicOpusEncoder is a stub when built without darwin+cgo.
type DynamicOpusEncoder struct{}

func TryOpenDynamicOpusEncoder(sampleRate, channels, bitrateBps int) (*DynamicOpusEncoder, error) {
	return nil, errors.New("v8-audio: libopus dlopen unsupported on this platform")
}

func (e *DynamicOpusEncoder) Encode(pcm16 []byte) (byte, []byte, error) {
	return AudioCodecPCM16, pcm16, nil
}

func (e *DynamicOpusEncoder) Close() error { return nil }
