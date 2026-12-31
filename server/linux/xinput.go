package main

import (
	"context"
	"log"
	"math"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

const (
	xkShiftL   = 0xffe1
	xkControlL = 0xffe3

	uinputHiResPerDetent    = 120
	uinputHiResPerPx        = 1.2 // 120 hi-res units = 1 detent ~= 100 px
	maxWheelPixelsPerEvent  = 4000.0
	wheelFallbackStepPx     = 12.0
	wheelFallbackFreshMinPx = 4.0
	wheelFallbackResetIdle  = 250 * time.Millisecond
	wheelFallbackFreshIdle  = 100 * time.Millisecond
	hiResIdleReset          = 500 * time.Millisecond
	pasteClipboardTimeout   = 250 * time.Millisecond
)

// SmoothWheelHook optionally intercepts pixel-accurate wheel events (e.g. CDP
// semantic bridge when Chromium is open). Returning true marks the event handled.
type SmoothWheelHook func(hasPos bool, xPx, yPx int, dxPx, dyPx float64) bool

type smoothScroller interface {
	WheelPixels(dxPx, dyPx float64) error
	Close() error
}

// newNativeSmoothScroller is registered by init() in smooth_scroll_linux.go on Linux.
var newNativeSmoothScroller func(display string) (smoothScroller, error)

// HiResWheelAccumulator converts float browser pixel deltas into Linux REL_WHEEL_HI_RES /
// REL_HWHEEL_HI_RES units (120 units ~= 100 px) plus matched low-res detents every +/-120 units.
type HiResWheelAccumulator struct {
	remHiX     float64
	remHiY     float64
	detentAccX int32
	detentAccY int32
	lastAt     time.Time
}

func clampWheelPx(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v > maxWheelPixelsPerEvent {
		return maxWheelPixelsPerEvent
	}
	if v < -maxWheelPixelsPerEvent {
		return -maxWheelPixelsPerEvent
	}
	return v
}

func (a *HiResWheelAccumulator) Step(dxPx, dyPx float64, now time.Time) (hiX, lowX, hiY, lowY int32) {
	dxPx = clampWheelPx(dxPx)
	dyPx = clampWheelPx(dyPx)
	if dxPx == 0 && dyPx == 0 {
		return 0, 0, 0, 0
	}
	if !a.lastAt.IsZero() && now.Sub(a.lastAt) > hiResIdleReset {
		a.remHiX = 0
		a.remHiY = 0
		a.detentAccX = 0
		a.detentAccY = 0
	}
	a.lastAt = now

	if dyPx != 0 {
		scaledY := -dyPx*uinputHiResPerPx + a.remHiY
		hiY = int32(math.Round(scaledY))
		a.remHiY = scaledY - float64(hiY)
		if hiY != 0 {
			a.detentAccY += hiY
			lowY = a.detentAccY / uinputHiResPerDetent
			a.detentAccY -= lowY * uinputHiResPerDetent
		}
	}

	if dxPx != 0 {
		scaledX := dxPx*uinputHiResPerPx + a.remHiX
		hiX = int32(math.Round(scaledX))
		a.remHiX = scaledX - float64(hiX)
		if hiX != 0 {
			a.detentAccX += hiX
			lowX = a.detentAccX / uinputHiResPerDetent
			a.detentAccX -= lowX * uinputHiResPerDetent
		}
	}

	return hiX, lowX, hiY, lowY
}

type fallbackWheelAccumulator struct {
	remX     float64
	remY     float64
	lastDirX int
	lastDirY int
	lastAt   time.Time
}

func (f *fallbackWheelAccumulator) Step(dxPx, dyPx float64, now time.Time) (stepsX, stepsY int) {
	dxPx = clampWheelPx(dxPx)
	dyPx = clampWheelPx(dyPx)
	if dxPx == 0 && dyPx == 0 {
		return 0, 0
	}

	elapsed := time.Duration(math.MaxInt64)
	if !f.lastAt.IsZero() {
		elapsed = now.Sub(f.lastAt)
	}
	if elapsed > wheelFallbackResetIdle {
		f.remX = 0
		f.remY = 0
		f.lastDirX = 0
		f.lastDirY = 0
	}
	reversedX := false
	reversedY := false
	if dxPx != 0 {
		dirX := 1
		if dxPx < 0 {
			dirX = -1
		}
		if f.lastDirX != 0 && dirX != f.lastDirX {
			f.remX = 0
			reversedX = true
		}
		f.lastDirX = dirX
	}
	if dyPx != 0 {
		dirY := 1
		if dyPx < 0 {
			dirY = -1
		}
		if f.lastDirY != 0 && dirY != f.lastDirY {
			f.remY = 0
			reversedY = true
		}
		f.lastDirY = dirY
	}
	isFresh := elapsed > wheelFallbackFreshIdle
	f.lastAt = now

	f.remX += dxPx
	f.remY += dyPx

	stepsY = int(math.Trunc(f.remY / wheelFallbackStepPx))
	if (isFresh || reversedY) && stepsY == 0 && math.Abs(f.remY) >= wheelFallbackFreshMinPx {
		if f.remY > 0 {
			stepsY = 1
		} else {
			stepsY = -1
		}
		f.remY = 0
	} else if stepsY != 0 {
		f.remY -= float64(stepsY) * wheelFallbackStepPx
	}

	stepsX = int(math.Trunc(f.remX / wheelFallbackStepPx))
	if (isFresh || reversedX) && stepsX == 0 && math.Abs(f.remX) >= wheelFallbackFreshMinPx {
		if f.remX > 0 {
			stepsX = 1
		} else {
			stepsX = -1
		}
		f.remX = 0
	} else if stepsX != 0 {
		f.remX -= float64(stepsX) * wheelFallbackStepPx
	}

	return stepsX, stepsY
}

type keyMappingEntry struct {
	code  xproto.Keycode
	shift bool
}

type XInputInjector struct {
	mu            sync.Mutex
	conn          *xgb.Conn
	display       string
	root          xproto.Window
	width         int
	height        int
	keymap        map[xproto.Keysym]keyMappingEntry
	heldKeysyms   map[uint32]struct{}
	shiftKeycode  xproto.Keycode
	ctrlKeycode   xproto.Keycode
	shiftDown     bool
	uinput        smoothScroller
	uinputFailed  bool
	smoothHook    SmoothWheelHook
	fallbackWheel fallbackWheelAccumulator
	fakeInputFn   func(evType byte, detail byte, rootX, rootY int16)
	pasteClipFn   func(display, text string) error
}

func NewXInputInjector(display string, width, height int) (*XInputInjector, error) {
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, err
	}
	if err := xtest.Init(conn); err != nil {
		conn.Close()
		return nil, err
	}
	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)
	inj := &XInputInjector{
		conn:        conn,
		display:     display,
		root:        screen.Root,
		width:       width,
		height:      height,
		keymap:      make(map[xproto.Keysym]keyMappingEntry),
		heldKeysyms: make(map[uint32]struct{}),
	}
	if int(screen.WidthInPixels) > 0 && int(screen.HeightInPixels) > 0 {
		inj.width = int(screen.WidthInPixels)
		inj.height = int(screen.HeightInPixels)
	}
	inj.loadKeymapLocked(setup.MinKeycode, setup.MaxKeycode)
	if newNativeSmoothScroller != nil {
		if sc, scErr := newNativeSmoothScroller(display); scErr == nil && sc != nil {
			inj.uinput = sc
		}
	}
	go func() {
		for {
			ev, xerr := conn.WaitForEvent()
			if ev == nil && xerr == nil {
				return
			}
		}
	}()
	return inj, nil
}

func (x *XInputInjector) loadKeymapLocked(minCode, maxCode xproto.Keycode) {
	count := byte(maxCode - minCode + 1)
	reply, err := xproto.GetKeyboardMapping(x.conn, minCode, count).Reply()
	if err != nil {
		log.Printf("v8-xinput: failed to load keymap: %v", err)
		return
	}
	perKey := int(reply.KeysymsPerKeycode)
	if perKey <= 0 {
		return
	}
	for i := range int(count) {
		code := xproto.Keycode(int(minCode) + i)
		base := i * perKey
		if base >= len(reply.Keysyms) {
			break
		}
		ks0 := reply.Keysyms[base]
		if ks0 != 0 {
			if _, exists := x.keymap[ks0]; !exists {
				x.keymap[ks0] = keyMappingEntry{code: code, shift: false}
			}
			if ks0 == xkShiftL {
				x.shiftKeycode = code
			}
			if ks0 == xkControlL {
				x.ctrlKeycode = code
			}
		}
		if perKey > 1 && base+1 < len(reply.Keysyms) {
			ks1 := reply.Keysyms[base+1]
			if ks1 != 0 && ks1 != ks0 {
				if _, exists := x.keymap[ks1]; !exists {
					x.keymap[ks1] = keyMappingEntry{code: code, shift: true}
				}
			}
		}
	}
}

func (x *XInputInjector) SetSize(width, height int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if width > 0 && height > 0 {
		x.width = width
		x.height = height
	}
}

func (x *XInputInjector) clampCoords(nx, ny float64) (int16, int16) {
	if nx < 0 {
		nx = 0
	} else if nx > 1 {
		nx = 1
	}
	if ny < 0 {
		ny = 0
	} else if ny > 1 {
		ny = 1
	}
	maxW := x.width - 1
	if maxW < 0 {
		maxW = 0
	}
	maxH := x.height - 1
	if maxH < 0 {
		maxH = 0
	}
	px := int16(nx * float64(maxW))
	py := int16(ny * float64(maxH))
	return px, py
}

func (x *XInputInjector) Move(nx, ny float64) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil {
		return
	}
	px, py := x.clampCoords(nx, ny)
	xtest.FakeInput(x.conn, xproto.MotionNotify, 0, xproto.TimeCurrentTime, x.root, px, py, 0)
}

func (x *XInputInjector) Button(button byte, down bool, nx, ny float64) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil {
		return
	}
	px, py := x.clampCoords(nx, ny)
	xtest.FakeInput(x.conn, xproto.MotionNotify, 0, xproto.TimeCurrentTime, x.root, px, py, 0)
	evType := byte(xproto.ButtonRelease)
	if down {
		evType = xproto.ButtonPress
	}
	xtest.FakeInput(x.conn, evType, button, xproto.TimeCurrentTime, x.root, 0, 0, 0)
}

func (x *XInputInjector) SetSmoothWheelHook(fn SmoothWheelHook) {
	x.mu.Lock()
	x.smoothHook = fn
	x.mu.Unlock()
}

func (x *XInputInjector) SmoothScrollMode() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.smoothHook != nil {
		return "hook"
	}
	if x.uinput != nil && !x.uinputFailed {
		return "uinput"
	}
	return "xtest"
}

func (x *XInputInjector) Wheel(dx, dy int) {
	x.WheelAt(false, 0, 0, dx, dy)
}

func (x *XInputInjector) emitWheelButtonsLocked(dx, dy int) {
	if x.conn == nil {
		return
	}
	sendSteps := func(btn byte, steps int) {
		if steps > 12 {
			steps = 12
		}
		for range steps {
			xtest.FakeInput(x.conn, xproto.ButtonPress, btn, xproto.TimeCurrentTime, x.root, 0, 0, 0)
			xtest.FakeInput(x.conn, xproto.ButtonRelease, btn, xproto.TimeCurrentTime, x.root, 0, 0, 0)
		}
	}
	if dy < 0 {
		sendSteps(4, -dy)
	} else if dy > 0 {
		sendSteps(5, dy)
	}
	if dx < 0 {
		sendSteps(6, -dx)
	} else if dx > 0 {
		sendSteps(7, dx)
	}
}

func (x *XInputInjector) WheelAt(hasPos bool, nx, ny float64, dx, dy int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil {
		return
	}
	if hasPos {
		px, py := x.clampCoords(nx, ny)
		xtest.FakeInput(x.conn, xproto.MotionNotify, 0, xproto.TimeCurrentTime, x.root, px, py, 0)
	}
	x.emitWheelButtonsLocked(dx, dy)
}

func (x *XInputInjector) WheelPixels(hasPos bool, nx, ny float64, dxPx, dyPx float64) {
	dxPx = clampWheelPx(dxPx)
	dyPx = clampWheelPx(dyPx)
	if dxPx == 0 && dyPx == 0 {
		return
	}

	x.mu.Lock()
	var px, py int16
	if hasPos {
		px, py = x.clampCoords(nx, ny)
		if x.conn != nil {
			xtest.FakeInput(x.conn, xproto.MotionNotify, 0, xproto.TimeCurrentTime, x.root, px, py, 0)
		}
	}
	hook := x.smoothHook
	x.mu.Unlock()

	if hook != nil && hook(hasPos, int(px), int(py), dxPx, dyPx) {
		return
	}

	x.mu.Lock()
	uinput := x.uinput
	uinputOK := uinput != nil && !x.uinputFailed
	x.mu.Unlock()

	if uinputOK {
		if err := uinput.WheelPixels(dxPx, dyPx); err == nil {
			return
		} else {
			x.mu.Lock()
			if !x.uinputFailed {
				x.uinputFailed = true
				log.Printf("v8-xinput: /dev/uinput write failed (%v); falling back to smooth-accumulated XTest", err)
			}
			x.mu.Unlock()
		}
	}

	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil {
		return
	}
	stepsX, stepsY := x.fallbackWheel.Step(dxPx, dyPx, time.Now())
	if stepsX != 0 || stepsY != 0 {
		x.emitWheelButtonsLocked(stepsX, stepsY)
	}
}

func (x *XInputInjector) fakeInputLocked(evType byte, detail byte, rootX, rootY int16) {
	if x.fakeInputFn != nil {
		x.fakeInputFn(evType, detail, rootX, rootY)
		return
	}
	if x.conn == nil {
		return
	}
	xtest.FakeInput(x.conn, evType, detail, xproto.TimeCurrentTime, x.root, rootX, rootY, 0)
}

func (x *XInputInjector) ReleaseAll() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil && x.fakeInputFn == nil {
		return
	}
	x.shiftDown = false
	releasedCodes := make(map[xproto.Keycode]struct{}, len(x.heldKeysyms)+8)
	for ksVal := range x.heldKeysyms {
		if entry, ok := x.keymap[xproto.Keysym(ksVal)]; ok {
			if _, already := releasedCodes[entry.code]; !already {
				x.fakeInputLocked(xproto.KeyRelease, byte(entry.code), 0, 0)
				releasedCodes[entry.code] = struct{}{}
			}
		}
		delete(x.heldKeysyms, ksVal)
	}
	mods := []xproto.Keysym{0xffe1, 0xffe2, 0xffe3, 0xffe4, 0xffe9, 0xffea, 0xffeb, 0xffec}
	for _, ks := range mods {
		if entry, ok := x.keymap[ks]; ok {
			if _, already := releasedCodes[entry.code]; !already {
				x.fakeInputLocked(xproto.KeyRelease, byte(entry.code), 0, 0)
				releasedCodes[entry.code] = struct{}{}
			}
		}
	}
	for btn := byte(1); btn <= 3; btn++ {
		x.fakeInputLocked(xproto.ButtonRelease, btn, 0, 0)
	}
}

func (x *XInputInjector) Key(keysym uint32, down bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil && x.fakeInputFn == nil {
		return
	}
	ks := xproto.Keysym(keysym)
	if ks == 0xffe1 || ks == 0xffe2 {
		x.shiftDown = down
	}
	entry, ok := x.keymap[ks]
	if !ok {
		if !down && x.heldKeysyms != nil {
			delete(x.heldKeysyms, keysym)
		}
		return
	}
	if x.heldKeysyms == nil {
		x.heldKeysyms = make(map[uint32]struct{})
	}
	if down {
		x.heldKeysyms[keysym] = struct{}{}
	} else {
		delete(x.heldKeysyms, keysym)
	}
	evType := byte(xproto.KeyRelease)
	if down {
		evType = xproto.KeyPress
	}
	synthShift := down && entry.shift && !x.shiftDown && x.shiftKeycode != 0
	if synthShift {
		x.fakeInputLocked(xproto.KeyPress, byte(x.shiftKeycode), 0, 0)
	}
	x.fakeInputLocked(evType, byte(entry.code), 0, 0)
	if synthShift {
		x.fakeInputLocked(xproto.KeyRelease, byte(x.shiftKeycode), 0, 0)
	}
}

func syncPopulateClipboardForPaste(display, text string) error {
	type clipCmd struct {
		bin  string
		args []string
	}
	candidates := make([]clipCmd, 0, 2)
	if p, err := exec.LookPath("xsel"); err == nil {
		candidates = append(candidates, clipCmd{bin: p, args: []string{"--clipboard", "--input"}})
	}
	if p, err := exec.LookPath("xclip"); err == nil {
		candidates = append(candidates, clipCmd{bin: p, args: []string{"-selection", "clipboard", "-in"}})
	}
	if len(candidates) == 0 {
		return exec.ErrNotFound
	}
	var lastErr error
	for _, c := range candidates {
		ctx, cancel := context.WithTimeout(context.Background(), pasteClipboardTimeout)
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

func (x *XInputInjector) Paste(text string) {
	if text == "" {
		return
	}
	x.mu.Lock()
	display := x.display
	clipFn := x.pasteClipFn
	x.mu.Unlock()

	if clipFn == nil {
		clipFn = syncPopulateClipboardForPaste
	}
	if err := clipFn(display, text); err != nil {
		log.Printf("v8-xinput: clipboard populate before paste failed: %v", err)
		return
	}

	x.mu.Lock()
	defer x.mu.Unlock()
	if x.conn == nil && x.fakeInputFn == nil {
		return
	}
	vEntry, ok := x.keymap[xproto.Keysym('v')]
	if !ok || x.ctrlKeycode == 0 {
		return
	}
	x.fakeInputLocked(xproto.KeyPress, byte(x.ctrlKeycode), 0, 0)
	x.fakeInputLocked(xproto.KeyPress, byte(vEntry.code), 0, 0)
	x.fakeInputLocked(xproto.KeyRelease, byte(vEntry.code), 0, 0)
	x.fakeInputLocked(xproto.KeyRelease, byte(x.ctrlKeycode), 0, 0)
}

func (x *XInputInjector) Close() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.uinput != nil {
		_ = x.uinput.Close()
		x.uinput = nil
	}
	if x.conn != nil {
		x.conn.Close()
		x.conn = nil
	}
}
