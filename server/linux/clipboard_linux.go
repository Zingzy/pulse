//go:build linux

package main

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"time"
)

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.max - l.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = l.buf.Write(p)
		} else {
			_, _ = l.buf.Write(p[:rem])
		}
	}
	return len(p), nil
}

// SetClipboard writes text into the X11 CLIPBOARD selection using xclip or xsel.
// It uses a 500ms timeout, avoids blocking on the forked selection owner by keeping
// stdout/stderr attached to /dev/null, and returns nil safely if neither tool exists.
func SetClipboard(display, text string) error {
	if len(text) > maxClipboardBytes {
		text = text[:maxClipboardBytes]
	}

	type clipCmd struct {
		bin  string
		args []string
	}
	candidates := make([]clipCmd, 0, 2)
	if p, err := exec.LookPath("xclip"); err == nil {
		candidates = append(candidates, clipCmd{bin: p, args: []string{"-selection", "clipboard", "-i"}})
	}
	if p, err := exec.LookPath("xsel"); err == nil {
		candidates = append(candidates, clipCmd{bin: p, args: []string{"-b", "-i"}})
	}
	if len(candidates) == 0 {
		return nil
	}

	var lastErr error
	for _, c := range candidates {
		ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
		cmd := exec.CommandContext(ctx, c.bin, c.args...)
		cmd.Env = envWithDisplay(display)
		cmd.Stdin = strings.NewReader(text)
		cmd.Stdout = nil
		cmd.Stderr = nil
		cmd.WaitDelay = 50 * time.Millisecond
		err := cmd.Run()
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return lastErr
}

// GetClipboard reads the X11 CLIPBOARD selection using xclip or xsel with a 500ms timeout.
// It returns ("", nil) safely when neither tool is installed or the clipboard is empty.
func GetClipboard(display string) (string, error) {
	type clipCmd struct {
		bin  string
		args []string
	}
	candidates := make([]clipCmd, 0, 2)
	if p, err := exec.LookPath("xclip"); err == nil {
		candidates = append(candidates, clipCmd{bin: p, args: []string{"-selection", "clipboard", "-o"}})
	}
	if p, err := exec.LookPath("xsel"); err == nil {
		candidates = append(candidates, clipCmd{bin: p, args: []string{"-b", "-o"}})
	}
	if len(candidates) == 0 {
		return "", nil
	}

	var lastErr error
	for _, c := range candidates {
		ctx, cancel := context.WithTimeout(context.Background(), clipboardTimeout)
		cmd := exec.CommandContext(ctx, c.bin, c.args...)
		cmd.Env = envWithDisplay(display)
		stdout := &limitedBuffer{max: maxClipboardBytes}
		stderr := &limitedBuffer{max: 512}
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		cmd.WaitDelay = 50 * time.Millisecond
		err := cmd.Run()
		cancel()
		if err == nil {
			return stdout.buf.String(), nil
		}
		errMsg := strings.ToLower(stderr.buf.String())
		if stdout.buf.Len() == 0 &&
			!strings.Contains(errMsg, "can't open display") &&
			(strings.Contains(errMsg, "not available") ||
				strings.Contains(errMsg, "no selection") ||
				strings.Contains(errMsg, "empty") ||
				errMsg == "") {
			return "", nil
		}
		lastErr = err
	}
	return "", lastErr
}
