package main

import (
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	// maxClipboardBytes caps synced UTF-8 clipboard payloads at 1 MiB (parity with Linux v8).
	maxClipboardBytes = 1 << 20

	// DefaultClipboardPollInterval checks NSPasteboard changeCount every 500 ms while viewers are connected.
	DefaultClipboardPollInterval = 500 * time.Millisecond
)

var (
	// ErrClipboardWriteBlockedInTest is returned if NSPasteboardClipboard.Write is ever
	// invoked under `go test` so unit tests can never overwrite the user's real macOS clipboard.
	ErrClipboardWriteBlockedInTest = errors.New("pulse-v8-gpu: NSPasteboard write blocked during go test")
)

// ClipboardProvider abstracts OS or in-memory clipboard access with fast changeCount polling.
type ClipboardProvider interface {
	Read() (string, error)
	Write(text string) error
	ChangeCount() int64
}

// MemoryClipboard is a thread-safe in-memory ClipboardProvider used for unit tests
// and --demo mode so the host's real OS clipboard is never touched.
type MemoryClipboard struct {
	mu          sync.Mutex
	text        string
	changeCount int64
}

func NewMemoryClipboard() *MemoryClipboard {
	return &MemoryClipboard{}
}

func (m *MemoryClipboard) Read() (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.text, nil
}

func (m *MemoryClipboard) Write(text string) error {
	text = truncateClipboardUTF8(text, maxClipboardBytes)
	m.mu.Lock()
	m.text = text
	m.changeCount++
	m.mu.Unlock()
	return nil
}

func (m *MemoryClipboard) ChangeCount() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changeCount
}

func truncateClipboardUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}

// ClipboardSync coordinates bidirectional clipboard updates with ChangeCount()-gated
// polling and echo suppression so client-originated writes are never echoed back.
type ClipboardSync struct {
	provider ClipboardProvider

	mu        sync.Mutex
	hasCount  bool
	lastCount int64
	lastText  string
}

func NewClipboardSync(provider ClipboardProvider) *ClipboardSync {
	if provider == nil {
		provider = NewMemoryClipboard()
	}
	return &ClipboardSync{
		provider: provider,
	}
}

func (c *ClipboardSync) Provider() ClipboardProvider {
	if c == nil {
		return nil
	}
	return c.provider
}

// Seed records the current ChangeCount without reading or broadcasting existing clipboard data.
func (c *ClipboardSync) Seed() {
	if c == nil || c.provider == nil {
		return
	}
	cnt := c.provider.ChangeCount()
	c.mu.Lock()
	c.lastCount = cnt
	c.hasCount = true
	c.mu.Unlock()
}

// Read returns the current clipboard text (falling back to the last observed value on empty read).
func (c *ClipboardSync) Read() (string, error) {
	if c == nil || c.provider == nil {
		return "", nil
	}
	text, err := c.provider.Read()
	if err != nil {
		c.mu.Lock()
		last := c.lastText
		c.mu.Unlock()
		return last, err
	}
	return text, nil
}

// Write writes text to the backing ClipboardProvider and updates the observed ChangeCount
// and text atomically so subsequent Poll() calls will not echo the same payload back.
func (c *ClipboardSync) Write(text string) (bool, error) {
	if c == nil || c.provider == nil {
		return false, nil
	}
	text = truncateClipboardUTF8(text, maxClipboardBytes)

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.provider.Write(text); err != nil {
		return false, err
	}
	changed := text != "" && text != c.lastText
	c.lastText = text
	c.lastCount = c.provider.ChangeCount()
	c.hasCount = true
	return changed, nil
}

// Poll checks ChangeCount() and only reads from the provider when ChangeCount() advanced.
// Returns (text, true, nil) only when new non-empty text differs from the last observed value.
func (c *ClipboardSync) Poll() (string, bool, error) {
	if c == nil || c.provider == nil {
		return "", false, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	cnt := c.provider.ChangeCount()
	if c.hasCount && cnt == c.lastCount {
		return "", false, nil
	}
	text, err := c.provider.Read()
	if err != nil {
		return "", false, err
	}
	c.lastCount = cnt
	c.hasCount = true
	text = truncateClipboardUTF8(text, maxClipboardBytes)
	if text == "" || text == c.lastText {
		return text, false, nil
	}
	c.lastText = text
	return text, true, nil
}

// BuildClipboardJSON encodes a wire-compatible {t:"clip", text} control envelope.
func BuildClipboardJSON(text string) (string, error) {
	raw, err := json.Marshal(ClipboardMessage{
		Type: "clip",
		Text: text,
	})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}
