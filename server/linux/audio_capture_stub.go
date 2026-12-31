//go:build !linux

package main

func openPlatformAudioSource(opts AudioCaptureOptions) (AudioSource, error) {
	opts = normalizeAudioCaptureOptions(opts)
	if opts.DemoAudio {
		return NewSineToneAudioSource(
			opts.DemoFreqHz,
			8192,
			opts.SampleRate,
			opts.Channels,
			opts.FrameMs,
			0,
			true,
		), nil
	}
	return nil, ErrAudioUnavailable
}
