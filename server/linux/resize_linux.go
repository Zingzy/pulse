//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const resizeCmdTimeout = 2 * time.Second

func runDisplayCmd(display, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), resizeCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = envWithDisplay(display)
	return cmd.CombinedOutput()
}

// ApplyDisplayResize attempts a best-effort RandR mode switch on Linux X11/Xvfb/Xorg.
// It never panics and returns a descriptive error if xrandr is unavailable or Xvfb
// does not support dynamic mode switching.
func ApplyDisplayResize(display string, width, height, fps int) error {
	w, h := ClampResizeDimensions(width, height)
	if fps <= 0 {
		fps = 60
	}

	xrandrPath, err := exec.LookPath("xrandr")
	if err != nil {
		return fmt.Errorf("xrandr not installed: %w", err)
	}

	qOut, qErr := runDisplayCmd(display, xrandrPath, "--query")
	if qErr != nil && len(qOut) == 0 {
		return fmt.Errorf("xrandr --query failed: %w", qErr)
	}

	output, modes := parseXrandrQuery(string(qOut))
	wantMode := fmt.Sprintf("%dx%d", w, h)

	if output == "" {
		if fbOut, fbErr := runDisplayCmd(display, xrandrPath, "--fb", wantMode); fbErr != nil {
			return fmt.Errorf("xrandr no connected output and --fb %s failed: %w (%s)", wantMode, fbErr, strings.TrimSpace(string(fbOut)))
		}
		return nil
	}

	if modes[wantMode] {
		if _, err := runDisplayCmd(display, xrandrPath, "--output", output, "--mode", wantMode); err == nil {
			return nil
		}
	}

	var modeName string
	var timingArgs []string
	var hasModeline bool

	wStr := strconv.Itoa(w)
	hStr := strconv.Itoa(h)
	fpsStr := strconv.Itoa(fps)

	if cvtPath, cvtErr := exec.LookPath("cvt"); cvtErr == nil {
		if out, err := runDisplayCmd(display, cvtPath, wStr, hStr, fpsStr); err == nil {
			modeName, timingArgs, hasModeline = parseModeline(string(out))
		}
	}
	if !hasModeline {
		if gtfPath, gtfErr := exec.LookPath("gtf"); gtfErr == nil {
			if out, err := runDisplayCmd(display, gtfPath, wStr, hStr, fpsStr); err == nil {
				modeName, timingArgs, hasModeline = parseModeline(string(out))
			}
		}
	}

	var lastErr error
	if hasModeline {
		if !modes[modeName] {
			newModeArgs := make([]string, 0, len(timingArgs)+2)
			newModeArgs = append(newModeArgs, "--newmode", modeName)
			newModeArgs = append(newModeArgs, timingArgs...)
			_, _ = runDisplayCmd(display, xrandrPath, newModeArgs...)
			_, _ = runDisplayCmd(display, xrandrPath, "--addmode", output, modeName)
		}
		if out, err := runDisplayCmd(display, xrandrPath, "--output", output, "--mode", modeName); err == nil {
			return nil
		} else {
			lastErr = fmt.Errorf("xrandr --output %s --mode %s failed: %w (%s)", output, modeName, err, strings.TrimSpace(string(out)))
		}
	}

	if !modes[wantMode] {
		if _, err := runDisplayCmd(display, xrandrPath, "--output", output, "--mode", wantMode); err == nil {
			return nil
		}
	}

	if out, err := runDisplayCmd(display, xrandrPath, "--fb", wantMode); err == nil {
		return nil
	} else if lastErr == nil {
		lastErr = fmt.Errorf("xrandr --fb %s failed: %w (%s)", wantMode, err, strings.TrimSpace(string(out)))
	}

	if lastErr == nil {
		return errors.New("xrandr resize did not apply")
	}
	return lastErr
}
