package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"log"
	"sync"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/damage"
	"github.com/jezek/xgb/xfixes"
	"github.com/jezek/xgb/xproto"
)

type CursorPayload struct {
	Type string `json:"t"`
	W    uint16 `json:"w"`
	H    uint16 `json:"h"`
	HX   uint16 `json:"hx"`
	HY   uint16 `json:"hy"`
	PNG  string `json:"png"`
}

type TextSender interface {
	SendText(text string)
}

type XWatcher struct {
	conn       *xgb.Conn
	root       xproto.Window
	damageID   damage.Damage
	onActivity func()

	mu         sync.Mutex
	lastSerial uint32
	lastJSON   []byte
	textSubs   map[TextSender]struct{}
}

func NewXWatcher(display string, onActivity func()) (*XWatcher, error) {
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		return nil, err
	}
	setup := xproto.Setup(conn)
	root := setup.DefaultScreen(conn).Root

	w := &XWatcher{
		conn:       conn,
		root:       root,
		onActivity: onActivity,
		textSubs:   make(map[TextSender]struct{}),
	}

	if err := xfixes.Init(conn); err == nil {
		if _, err := xfixes.QueryVersion(conn, 5, 0).Reply(); err == nil {
			xfixes.SelectCursorInput(conn, root, xfixes.CursorNotifyMaskDisplayCursor)
			w.fetchAndBroadcastCursor()
		}
	} else {
		log.Printf("v8-xwatch: xfixes init failed: %v", err)
	}

	if err := damage.Init(conn); err == nil {
		if _, err := damage.QueryVersion(conn, 1, 1).Reply(); err == nil {
			dmgID, idErr := damage.NewDamageId(conn)
			if idErr == nil {
				damage.Create(conn, dmgID, xproto.Drawable(root), damage.ReportLevelNonEmpty)
				w.damageID = dmgID
			}
		}
	} else {
		log.Printf("v8-xwatch: damage init failed: %v", err)
	}

	go w.loop()
	return w, nil
}

func (w *XWatcher) Close() {
	if w != nil && w.conn != nil {
		w.conn.Close()
	}
}

func (w *XWatcher) SubscribeText(s TextSender) {
	if w == nil || s == nil {
		return
	}
	w.mu.Lock()
	w.textSubs[s] = struct{}{}
	cached := w.lastJSON
	w.mu.Unlock()
	if len(cached) > 0 {
		s.SendText(string(cached))
	}
}

func (w *XWatcher) UnsubscribeText(s TextSender) {
	if w == nil || s == nil {
		return
	}
	w.mu.Lock()
	delete(w.textSubs, s)
	w.mu.Unlock()
}

func (w *XWatcher) loop() {
	for {
		ev, xerr := w.conn.WaitForEvent()
		if ev == nil && xerr == nil {
			return
		}
		switch ev.(type) {
		case xfixes.CursorNotifyEvent:
			w.fetchAndBroadcastCursor()
		case damage.NotifyEvent:
			if w.damageID != 0 {
				damage.Subtract(w.conn, w.damageID, 0, 0)
			}
			if w.onActivity != nil {
				w.onActivity()
			}
		}
	}
}

func (w *XWatcher) fetchAndBroadcastCursor() {
	reply, err := xfixes.GetCursorImage(w.conn).Reply()
	if err != nil || reply == nil || reply.Width == 0 || reply.Height == 0 {
		return
	}
	w.mu.Lock()
	if reply.CursorSerial == w.lastSerial && len(w.lastJSON) > 0 {
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()

	width := int(reply.Width)
	height := int(reply.Height)
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for i, px := range reply.CursorImage {
		if i >= width*height {
			break
		}
		a := uint8(px >> 24)
		r := uint8(px >> 16)
		g := uint8(px >> 8)
		b := uint8(px)
		if a > 0 && a < 255 {
			r = uint8(min(255, int(r)*255/int(a)))
			g = uint8(min(255, int(g)*255/int(a)))
			b = uint8(min(255, int(b)*255/int(a)))
		}
		off := i * 4
		img.Pix[off+0] = r
		img.Pix[off+1] = g
		img.Pix[off+2] = b
		img.Pix[off+3] = a
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return
	}
	payload := CursorPayload{
		Type: "cursor",
		W:    reply.Width,
		H:    reply.Height,
		HX:   reply.Xhot,
		HY:   reply.Yhot,
		PNG:  base64.StdEncoding.EncodeToString(buf.Bytes()),
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}

	w.mu.Lock()
	w.lastSerial = reply.CursorSerial
	w.lastJSON = data
	textTargets := make([]TextSender, 0, len(w.textSubs))
	for ts := range w.textSubs {
		textTargets = append(textTargets, ts)
	}
	w.mu.Unlock()

	text := string(data)
	for _, ts := range textTargets {
		ts.SendText(text)
	}
}
