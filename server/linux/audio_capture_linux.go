//go:build linux

package main

import (
	"io"
	"log"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type cmdAudioSource struct {
	name      string
	cmd       *exec.Cmd
	stdout    io.ReadCloser
	closeOnce sync.Once
	waitDone  chan struct{}
}

func startCmdAudioSource(name, bin string, args []string) (*cmdAudioSource, error) {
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
	return &cmdAudioSource{
		name:     name,
		cmd:      cmd,
		stdout:   stdout,
		waitDone: waitDone,
	}, nil
}

func (c *cmdAudioSource) Name() string {
	return c.name
}

func (c *cmdAudioSource) ReadFrame(dst []byte) (int, error) {
	return io.ReadFull(c.stdout, dst)
}

func (c *cmdAudioSource) Close() error {
	c.closeOnce.Do(func() {
		if c.cmd != nil && c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		if c.stdout != nil {
			_ = c.stdout.Close()
		}
		if c.waitDone != nil {
			select {
			case <-c.waitDone:
			case <-time.After(500 * time.Millisecond):
			}
		}
	})
	return nil
}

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
	if !opts.Enabled {
		return nil, ErrAudioUnavailable
	}

	// Prefer PipeWire native monitor capture (`pw-cat`), then fall back to PulseAudio (`parec`).
	if !strings.EqualFold(strings.TrimSpace(opts.PwCatPath), "none") {
		pwBin := strings.TrimSpace(opts.PwCatPath)
		if pwBin == "" {
			if found, err := exec.LookPath("pw-cat"); err == nil {
				pwBin = found
			}
		}
		if pwBin != "" {
			args := buildPwCatArgs(opts.Device, opts.SampleRate, opts.Channels, opts.FrameMs)
			name := "pw-cat"
			if dev := strings.TrimSpace(opts.Device); dev != "" {
				name = "pw-cat:" + dev
			}
			src, err := startCmdAudioSource(name, pwBin, args)
			if err == nil {
				log.Printf("v8-audio: capturing live Linux desktop audio via %s (%dHz %dch %dms)", name, opts.SampleRate, opts.Channels, opts.FrameMs)
				return src, nil
			}
			log.Printf("v8-audio: pw-cat unavailable (%v); trying parec", err)
		}
	}

	if !strings.EqualFold(strings.TrimSpace(opts.ParecPath), "none") {
		paBin := strings.TrimSpace(opts.ParecPath)
		if paBin == "" {
			if found, err := exec.LookPath("parec"); err == nil {
				paBin = found
			}
		}
		if paBin != "" {
			dev := strings.TrimSpace(opts.Device)
			if dev == "" {
				dev = detectDefaultMonitorDevice()
			}
			args := buildParecArgs(dev, opts.SampleRate, opts.Channels, opts.FrameMs)
			name := "parec"
			if dev != "" {
				name = "parec:" + dev
			}
			src, err := startCmdAudioSource(name, paBin, args)
			if err == nil {
				log.Printf("v8-audio: capturing live Linux desktop audio via %s (%dHz %dch %dms)", name, opts.SampleRate, opts.Channels, opts.FrameMs)
				return src, nil
			}
			log.Printf("v8-audio: parec unavailable (%v); running as 0%% CPU silent no-op", err)
		}
	}

	return nil, ErrAudioUnavailable
}
