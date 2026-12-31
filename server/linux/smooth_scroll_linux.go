//go:build linux

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	evSyn uint16 = 0x00
	evKey uint16 = 0x01
	evRel uint16 = 0x02

	synReport uint16 = 0x00

	relX           uint16 = 0x00
	relY           uint16 = 0x01
	relHWheel      uint16 = 0x06
	relWheel       uint16 = 0x08
	relWheelHiRes  uint16 = 0x0b
	relHWheelHiRes uint16 = 0x0c

	btnLeft   uint16 = 0x110
	btnRight  uint16 = 0x111
	btnMiddle uint16 = 0x112

	busUSB uint16 = 0x03

	uinputMaxNameSize = 80
	uinputAbsCount    = 64

	uiDevCreate  uintptr = 0x00005501
	uiDevDestroy uintptr = 0x00005502
	uiDevSetup   uintptr = 0x405c5503
	uiSetEvBit   uintptr = 0x40045564
	uiSetKeyBit  uintptr = 0x40045565
	uiSetRelBit  uintptr = 0x40045566
)

type uinputInputID struct {
	BusType uint16
	Vendor  uint16
	Product uint16
	Version uint16
}

type uinputSetup struct {
	ID           uinputInputID
	Name         [uinputMaxNameSize]byte
	FFEffectsMax uint32
}

type uinputUserDev struct {
	Name         [uinputMaxNameSize]byte
	ID           uinputInputID
	FFEffectsMax uint32
	AbsMax       [uinputAbsCount]int32
	AbsMin       [uinputAbsCount]int32
	AbsFuzz      [uinputAbsCount]int32
	AbsFlat      [uinputAbsCount]int32
}

type linuxInputEvent struct {
	Time  unix.Timeval
	Type  uint16
	Code  uint16
	Value int32
}

var (
	_ [92]byte   = [unsafe.Sizeof(uinputSetup{})]byte{}
	_ [1116]byte = [unsafe.Sizeof(uinputUserDev{})]byte{}
)

func init() {
	newNativeSmoothScroller = func(display string) (smoothScroller, error) {
		if !displaySupportsUInput(display) {
			return nil, nil
		}
		sc, err := NewUInputSmoothScroller()
		if err != nil {
			log.Printf("v8-xinput: /dev/uinput unavailable (%v); using smooth-accumulated XTest fallback", err)
			return nil, err
		}
		log.Printf("v8-xinput: /dev/uinput hi-res smooth wheel active on %s", display)
		return sc, nil
	}
}

func displaySupportsUInput(display string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PULSE_SMOOTH_SCROLL"))) {
	case "uinput", "1", "true", "force":
		return true
	case "xtest", "0", "false", "off":
		return false
	}

	dispNum, ok := parseX11DisplayNum(display)
	if !ok {
		return false
	}
	lockPath := fmt.Sprintf("/tmp/.X%d-lock", dispNum)
	rawPid, err := os.ReadFile(lockPath)
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPid)))
	if err != nil || pid <= 0 {
		return false
	}

	commBytes, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return false
	}
	comm := strings.TrimSpace(string(commBytes))
	switch comm {
	case "Xvfb":
		log.Printf("v8-xinput: display %s is Xvfb (pid=%d, no evdev); using smooth-accumulated XTest/CDP hook", display, pid)
		return false
	case "Xorg", "Xorg.bin", "Xwayland":
		fdDir := fmt.Sprintf("/proc/%d/fd", pid)
		entries, err := os.ReadDir(fdDir)
		if err != nil {
			return true
		}
		for _, entry := range entries {
			target, linkErr := os.Readlink(filepath.Join(fdDir, entry.Name()))
			if linkErr == nil && strings.HasPrefix(target, "/dev/input/event") {
				return true
			}
		}
		return true
	default:
		return false
	}
}

func parseX11DisplayNum(display string) (int, bool) {
	idx := strings.LastIndexByte(display, ':')
	if idx < 0 || idx+1 >= len(display) {
		return 0, false
	}
	rest := display[idx+1:]
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		rest = rest[:dot]
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func uinputIoctl(fd int, req, arg uintptr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, arg)
	if errno != 0 {
		return errno
	}
	return nil
}

type UInputSmoothScroller struct {
	mu  sync.Mutex
	fd  int
	acc HiResWheelAccumulator
}

func NewUInputSmoothScroller() (*UInputSmoothScroller, error) {
	var fd int
	var err error
	for _, devPath := range []string{"/dev/uinput", "/dev/input/uinput"} {
		fd, err = unix.Open(devPath, unix.O_WRONLY|unix.O_NONBLOCK, 0)
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open /dev/uinput: %w", err)
	}

	cleanup := func() {
		_ = unix.Close(fd)
	}

	for _, bit := range []uint16{evKey, evRel} {
		if err := uinputIoctl(fd, uiSetEvBit, uintptr(bit)); err != nil {
			cleanup()
			return nil, fmt.Errorf("UI_SET_EVBIT(0x%x): %w", bit, err)
		}
	}
	for _, bit := range []uint16{btnLeft, btnRight, btnMiddle} {
		if err := uinputIoctl(fd, uiSetKeyBit, uintptr(bit)); err != nil {
			cleanup()
			return nil, fmt.Errorf("UI_SET_KEYBIT(0x%x): %w", bit, err)
		}
	}
	for _, bit := range []uint16{relX, relY, relWheel, relWheelHiRes, relHWheel, relHWheelHiRes} {
		if err := uinputIoctl(fd, uiSetRelBit, uintptr(bit)); err != nil {
			cleanup()
			return nil, fmt.Errorf("UI_SET_RELBIT(0x%x): %w", bit, err)
		}
	}

	const devName = "Pulse Smooth Wheel"
	id := uinputInputID{
		BusType: busUSB,
		Vendor:  0x1d6b,
		Product: 0x0104,
		Version: 1,
	}

	var setup uinputSetup
	setup.ID = id
	copy(setup.Name[:uinputMaxNameSize-1], devName)
	if err := uinputIoctl(fd, uiDevSetup, uintptr(unsafe.Pointer(&setup))); err != nil {
		if errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) {
			var legacy uinputUserDev
			copy(legacy.Name[:uinputMaxNameSize-1], devName)
			legacy.ID = id
			raw := unsafe.Slice((*byte)(unsafe.Pointer(&legacy)), int(unsafe.Sizeof(legacy)))
			if _, werr := unix.Write(fd, raw); werr != nil {
				cleanup()
				return nil, fmt.Errorf("write legacy uinput_user_dev: %w", werr)
			}
		} else {
			cleanup()
			return nil, fmt.Errorf("UI_DEV_SETUP: %w", err)
		}
	}

	if err := uinputIoctl(fd, uiDevCreate, 0); err != nil {
		cleanup()
		return nil, fmt.Errorf("UI_DEV_CREATE: %w", err)
	}

	return &UInputSmoothScroller{fd: fd}, nil
}

func (u *UInputSmoothScroller) WheelPixels(dxPx, dyPx float64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.fd < 0 {
		return errors.New("uinput device closed")
	}

	hiX, lowX, hiY, lowY := u.acc.Step(dxPx, dyPx, time.Now())
	if hiX == 0 && lowX == 0 && hiY == 0 && lowY == 0 {
		return nil
	}

	var evs [5]linuxInputEvent
	n := 0
	if hiY != 0 {
		evs[n] = linuxInputEvent{Type: evRel, Code: relWheelHiRes, Value: hiY}
		n++
	}
	if lowY != 0 {
		evs[n] = linuxInputEvent{Type: evRel, Code: relWheel, Value: lowY}
		n++
	}
	if hiX != 0 {
		evs[n] = linuxInputEvent{Type: evRel, Code: relHWheelHiRes, Value: hiX}
		n++
	}
	if lowX != 0 {
		evs[n] = linuxInputEvent{Type: evRel, Code: relHWheel, Value: lowX}
		n++
	}
	evs[n] = linuxInputEvent{Type: evSyn, Code: synReport, Value: 0}
	n++

	raw := unsafe.Slice((*byte)(unsafe.Pointer(&evs[0])), n*int(unsafe.Sizeof(evs[0])))
	for len(raw) > 0 {
		written, err := unix.Write(u.fd, raw)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("uinput write: %w", err)
		}
		raw = raw[written:]
	}
	return nil
}

func (u *UInputSmoothScroller) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.fd < 0 {
		return nil
	}
	fd := u.fd
	u.fd = -1
	_ = uinputIoctl(fd, uiDevDestroy, 0)
	return unix.Close(fd)
}
