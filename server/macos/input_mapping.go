package main

import "math"

// DisplayBounds represents a macOS CoreGraphics logical display rectangle (points, not backing pixels).
type DisplayBounds struct {
	OriginX float64
	OriginY float64
	Width   float64
	Height  float64
}

// MacModifierMask mirrors CoreGraphics CGEventFlags modifier bits for platform-independent testing.
type MacModifierMask uint64

const (
	MacModShift   MacModifierMask = 0x00020000 // kCGEventFlagMaskShift
	MacModControl MacModifierMask = 0x00040000 // kCGEventFlagMaskControl
	MacModAlt     MacModifierMask = 0x00080000 // kCGEventFlagMaskAlternate
	MacModCommand MacModifierMask = 0x00100000 // kCGEventFlagMaskCommand
)

// MacMouseKind classifies planned CoreGraphics mouse events.
type MacMouseKind uint8

const (
	MacMouseMove MacMouseKind = iota
	MacMouseLeftDown
	MacMouseLeftUp
	MacMouseLeftDrag
	MacMouseRightDown
	MacMouseRightUp
	MacMouseRightDrag
	MacMouseCenterDown
	MacMouseCenterUp
	MacMouseCenterDrag
)

// MacKeyMapping is the resolved macOS virtual keycode / modifier / Unicode fallback for an X11 keysym.
type MacKeyMapping struct {
	KeyCode     int // -1 when Unicode fallback should be used
	IsModifier  bool
	ModBit      MacModifierMask
	UnicodeRune rune
}

const maxSmoothScrollPixels = 500

// ClampNormalized clamps a browser normalized coordinate into [0.0, 1.0], treating NaN/Inf safely.
func ClampNormalized(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0.0 {
		return 0.0
	}
	if v > 1.0 {
		return 1.0
	}
	return v
}

// ScaleNormalizedPoint maps normalized [0..1] viewport coordinates to display logical points.
func ScaleNormalizedPoint(nx, ny float64, bounds DisplayBounds) (x, y float64) {
	if bounds.Width <= 0 || bounds.Height <= 0 {
		return bounds.OriginX, bounds.OriginY
	}
	cx := ClampNormalized(nx)
	cy := ClampNormalized(ny)
	return bounds.OriginX + cx*bounds.Width, bounds.OriginY + cy*bounds.Height
}

// ClampScrollPixels converts browser wheel deltas (positive dy = scroll down) into
// macOS CGEventCreateScrollWheelEvent pixel units (negative = scroll down) clamped to [-500, 500].
func ClampScrollPixels(dx, dy float64) (wheelX, wheelY int32) {
	clamp := func(v float64) int32 {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return 0
		}
		n := int64(math.Round(-v))
		if n > maxSmoothScrollPixels {
			return maxSmoothScrollPixels
		}
		if n < -maxSmoothScrollPixels {
			return -maxSmoothScrollPixels
		}
		return int32(n)
	}
	return clamp(dx), clamp(dy)
}

// MapButtonEvent translates Pulse wire button conventions (1=left, 2=middle, 3=right)
// into a CoreGraphics mouse event kind and button bitmask (bit0=left, bit1=middle, bit2=right).
func MapButtonEvent(button byte, down bool) (kind MacMouseKind, buttonBit uint32) {
	switch button {
	case 3:
		if down {
			return MacMouseRightDown, 4
		}
		return MacMouseRightUp, 4
	case 2:
		if down {
			return MacMouseCenterDown, 2
		}
		return MacMouseCenterUp, 2
	default:
		if down {
			return MacMouseLeftDown, 1
		}
		return MacMouseLeftUp, 1
	}
}

// MapMoveEvent selects the correct CoreGraphics move vs drag event type from currently pressed buttons.
func MapMoveEvent(pressedMask uint32) MacMouseKind {
	switch {
	case pressedMask&1 != 0:
		return MacMouseLeftDrag
	case pressedMask&4 != 0:
		return MacMouseRightDrag
	case pressedMask&2 != 0:
		return MacMouseCenterDrag
	default:
		return MacMouseMove
	}
}

// MapX11KeysymToMac maps an X11 keysym (as emitted by pulse-video-client.js)
// to a macOS HIToolbox virtual keycode, modifier mask, or Unicode fallback rune.
func MapX11KeysymToMac(ks uint32) MacKeyMapping {
	switch ks {
	// Special navigation & editing keys
	case 0xff08:
		return MacKeyMapping{KeyCode: 0x33} // Backspace
	case 0xff09:
		return MacKeyMapping{KeyCode: 0x30} // Tab
	case 0xff0d:
		return MacKeyMapping{KeyCode: 0x24} // Return
	case 0xff1b:
		return MacKeyMapping{KeyCode: 0x35} // Escape
	case 0xffff:
		return MacKeyMapping{KeyCode: 0x75} // Forward Delete
	case 0xff50:
		return MacKeyMapping{KeyCode: 0x73} // Home
	case 0xff51:
		return MacKeyMapping{KeyCode: 0x7B} // ArrowLeft
	case 0xff52:
		return MacKeyMapping{KeyCode: 0x7E} // ArrowUp
	case 0xff53:
		return MacKeyMapping{KeyCode: 0x7C} // ArrowRight
	case 0xff54:
		return MacKeyMapping{KeyCode: 0x7D} // ArrowDown
	case 0xff55:
		return MacKeyMapping{KeyCode: 0x74} // PageUp
	case 0xff56:
		return MacKeyMapping{KeyCode: 0x79} // PageDown
	case 0xff57:
		return MacKeyMapping{KeyCode: 0x77} // End
	// Function keys
	case 0xffbe:
		return MacKeyMapping{KeyCode: 0x7A} // F1
	case 0xffbf:
		return MacKeyMapping{KeyCode: 0x78} // F2
	case 0xffc0:
		return MacKeyMapping{KeyCode: 0x63} // F3
	case 0xffc1:
		return MacKeyMapping{KeyCode: 0x76} // F4
	case 0xffc2:
		return MacKeyMapping{KeyCode: 0x60} // F5
	case 0xffc3:
		return MacKeyMapping{KeyCode: 0x61} // F6
	case 0xffc4:
		return MacKeyMapping{KeyCode: 0x62} // F7
	case 0xffc5:
		return MacKeyMapping{KeyCode: 0x64} // F8
	case 0xffc6:
		return MacKeyMapping{KeyCode: 0x65} // F9
	case 0xffc7:
		return MacKeyMapping{KeyCode: 0x6D} // F10
	case 0xffc8:
		return MacKeyMapping{KeyCode: 0x67} // F11
	case 0xffc9:
		return MacKeyMapping{KeyCode: 0x6F} // F12
	// Modifiers
	case 0xffe1:
		return MacKeyMapping{KeyCode: 0x38, IsModifier: true, ModBit: MacModShift}
	case 0xffe2:
		return MacKeyMapping{KeyCode: 0x3C, IsModifier: true, ModBit: MacModShift}
	case 0xffe3:
		return MacKeyMapping{KeyCode: 0x3B, IsModifier: true, ModBit: MacModControl}
	case 0xffe4:
		return MacKeyMapping{KeyCode: 0x3E, IsModifier: true, ModBit: MacModControl}
	case 0xffe9:
		return MacKeyMapping{KeyCode: 0x3A, IsModifier: true, ModBit: MacModAlt}
	case 0xffea:
		return MacKeyMapping{KeyCode: 0x3D, IsModifier: true, ModBit: MacModAlt}
	case 0xffeb:
		return MacKeyMapping{KeyCode: 0x37, IsModifier: true, ModBit: MacModCommand}
	case 0xffec:
		return MacKeyMapping{KeyCode: 0x36, IsModifier: true, ModBit: MacModCommand}
	// US ANSI letters
	case 'a', 'A':
		return MacKeyMapping{KeyCode: 0x00}
	case 's', 'S':
		return MacKeyMapping{KeyCode: 0x01}
	case 'd', 'D':
		return MacKeyMapping{KeyCode: 0x02}
	case 'f', 'F':
		return MacKeyMapping{KeyCode: 0x03}
	case 'h', 'H':
		return MacKeyMapping{KeyCode: 0x04}
	case 'g', 'G':
		return MacKeyMapping{KeyCode: 0x05}
	case 'z', 'Z':
		return MacKeyMapping{KeyCode: 0x06}
	case 'x', 'X':
		return MacKeyMapping{KeyCode: 0x07}
	case 'c', 'C':
		return MacKeyMapping{KeyCode: 0x08}
	case 'v', 'V':
		return MacKeyMapping{KeyCode: 0x09}
	case 'b', 'B':
		return MacKeyMapping{KeyCode: 0x0B}
	case 'q', 'Q':
		return MacKeyMapping{KeyCode: 0x0C}
	case 'w', 'W':
		return MacKeyMapping{KeyCode: 0x0D}
	case 'e', 'E':
		return MacKeyMapping{KeyCode: 0x0E}
	case 'r', 'R':
		return MacKeyMapping{KeyCode: 0x0F}
	case 'y', 'Y':
		return MacKeyMapping{KeyCode: 0x10}
	case 't', 'T':
		return MacKeyMapping{KeyCode: 0x11}
	case 'o', 'O':
		return MacKeyMapping{KeyCode: 0x1F}
	case 'u', 'U':
		return MacKeyMapping{KeyCode: 0x20}
	case 'i', 'I':
		return MacKeyMapping{KeyCode: 0x22}
	case 'p', 'P':
		return MacKeyMapping{KeyCode: 0x23}
	case 'l', 'L':
		return MacKeyMapping{KeyCode: 0x25}
	case 'j', 'J':
		return MacKeyMapping{KeyCode: 0x26}
	case 'k', 'K':
		return MacKeyMapping{KeyCode: 0x28}
	case 'n', 'N':
		return MacKeyMapping{KeyCode: 0x2D}
	case 'm', 'M':
		return MacKeyMapping{KeyCode: 0x2E}
	// Digits & punctuation
	case '1', '!':
		return MacKeyMapping{KeyCode: 0x12}
	case '2', '@':
		return MacKeyMapping{KeyCode: 0x13}
	case '3', '#':
		return MacKeyMapping{KeyCode: 0x14}
	case '4', '$':
		return MacKeyMapping{KeyCode: 0x15}
	case '5', '%':
		return MacKeyMapping{KeyCode: 0x17}
	case '6', '^':
		return MacKeyMapping{KeyCode: 0x16}
	case '7', '&':
		return MacKeyMapping{KeyCode: 0x1A}
	case '8', '*':
		return MacKeyMapping{KeyCode: 0x1C}
	case '9', '(':
		return MacKeyMapping{KeyCode: 0x19}
	case '0', ')':
		return MacKeyMapping{KeyCode: 0x1D}
	case '-', '_':
		return MacKeyMapping{KeyCode: 0x1B}
	case '=', '+':
		return MacKeyMapping{KeyCode: 0x18}
	case '[', '{':
		return MacKeyMapping{KeyCode: 0x21}
	case ']', '}':
		return MacKeyMapping{KeyCode: 0x1E}
	case '\\', '|':
		return MacKeyMapping{KeyCode: 0x2A}
	case ';', ':':
		return MacKeyMapping{KeyCode: 0x29}
	case '\'', '"':
		return MacKeyMapping{KeyCode: 0x27}
	case ',', '<':
		return MacKeyMapping{KeyCode: 0x2B}
	case '.', '>':
		return MacKeyMapping{KeyCode: 0x2F}
	case '/', '?':
		return MacKeyMapping{KeyCode: 0x2C}
	case '`', '~':
		return MacKeyMapping{KeyCode: 0x32}
	case ' ':
		return MacKeyMapping{KeyCode: 0x31}
	default:
		cp := ks
		if cp > 0x01000000 {
			cp -= 0x01000000
		}
		if cp >= 0x20 && cp <= 0xFFFF {
			return MacKeyMapping{KeyCode: -1, UnicodeRune: rune(cp)}
		}
		return MacKeyMapping{KeyCode: -1}
	}
}

// GuardedInputInjector wraps any InputInjector and enforces an explicit allowInput gate
// so automated tests or default sessions never inject live OS cursor/keyboard events.
type GuardedInputInjector struct {
	allow bool
	inner InputInjector
}

func NewGuardedInputInjector(allow bool, inner InputInjector) *GuardedInputInjector {
	return &GuardedInputInjector{allow: allow, inner: inner}
}

func (g *GuardedInputInjector) Allowed() bool {
	return g != nil && g.allow && g.inner != nil
}

func (g *GuardedInputInjector) Move(nx, ny float64) {
	if g.Allowed() {
		g.inner.Move(nx, ny)
	}
}

func (g *GuardedInputInjector) Button(button byte, down bool, nx, ny float64) {
	if g.Allowed() {
		g.inner.Button(button, down, nx, ny)
	}
}

func (g *GuardedInputInjector) Wheel(dx, dy int) {
	if g.Allowed() {
		g.inner.Wheel(dx, dy)
	}
}

func (g *GuardedInputInjector) WheelPixels(hasPos bool, nx, ny, dx, dy float64) {
	if g.Allowed() {
		g.inner.WheelPixels(hasPos, nx, ny, dx, dy)
	}
}

func (g *GuardedInputInjector) Key(keysym uint32, down bool) {
	if g.Allowed() {
		g.inner.Key(keysym, down)
	}
}

func (g *GuardedInputInjector) Paste(text string) {
	if g.Allowed() {
		g.inner.Paste(text)
	}
}

func (g *GuardedInputInjector) ReleaseAll() {
	if g.Allowed() {
		g.inner.ReleaseAll()
	}
}

func (g *GuardedInputInjector) Close() {
	if g != nil && g.inner != nil {
		g.inner.Close()
	}
}

var _ InputInjector = (*GuardedInputInjector)(nil)
