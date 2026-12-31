package main

import (
	"encoding/json"
	"log"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	wsClientQueueCap  = 64
	wsControlQueueCap = 64
	wsAudioQueueCap   = 8
	wsWriteTimeout    = 2 * time.Second
)

type wsOutMsg struct {
	binary bool
	data   []byte
}

type wsPingMessage struct {
	Type string  `json:"t"`
	Ts   float64 `json:"ts"`
}

type wsPongMessage struct {
	Type      string  `json:"t"`
	Ts        float64 `json:"ts"`
	ScrollAck bool    `json:"scrollAck"`
}

var (
	_ V8FrameSink          = (*wsV8Client)(nil)
	_ V8CursorSink         = (*wsV8Client)(nil)
	_ AudioSink            = (*wsV8Client)(nil)
	_ v8FrameAcceptChecker = (*wsV8Client)(nil)
)

type wsV8Client struct {
	id        uint64
	ctrlCh    chan wsOutMsg
	audioCh   chan wsOutMsg
	ch        chan wsOutMsg
	done      chan struct{}
	needKey   bool
	curEpoch  uint32
	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
	onResync  func()
}

func newWSV8Client(id uint64, onResync func()) *wsV8Client {
	return &wsV8Client{
		id:       id,
		ctrlCh:   make(chan wsOutMsg, wsControlQueueCap),
		audioCh:  make(chan wsOutMsg, wsAudioQueueCap),
		ch:       make(chan wsOutMsg, wsClientQueueCap),
		done:     make(chan struct{}),
		needKey:  true,
		onResync: onResync,
	}
}

func (c *wsV8Client) ClientID() uint64 {
	return c.id
}

func (c *wsV8Client) CanAcceptFrame(epoch uint32, isKey bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if isKey {
		return true
	}
	return !c.needKey && epoch == c.curEpoch
}

func (c *wsV8Client) SendFrame(packet []byte, epoch uint32, isKey bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if isKey {
		for {
			select {
			case <-c.ch:
			default:
				goto drained
			}
		}
	drained:
		c.curEpoch = epoch
		c.needKey = false
	} else if c.needKey || epoch != c.curEpoch {
		return false
	}

	select {
	case c.ch <- wsOutMsg{binary: true, data: packet}:
		return true
	default:
		for {
			select {
			case <-c.ch:
			default:
				goto cleared
			}
		}
	cleared:
		c.needKey = true
		if c.onResync != nil {
			go c.onResync()
		}
		return false
	}
}

func (c *wsV8Client) SendText(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.ctrlCh <- wsOutMsg{binary: false, data: []byte(text)}:
	default:
	}
}

// SendCursor queues a 0x09 binary cursor shape packet on the high-priority control channel
// so cursor updates are never blocked by video keyframe gating or queue drains.
func (c *wsV8Client) SendCursor(packet []byte) {
	if len(packet) == 0 {
		return
	}
	cp := make([]byte, len(packet))
	copy(cp, packet)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.ctrlCh <- wsOutMsg{binary: true, data: cp}:
	default:
	}
}

// SendAudioFrame queues a 0x04 binary audio frame on a bounded drop-oldest channel so
// lip-synced audio never blocks video encoding or stalls behind large keyframes.
func (c *wsV8Client) SendAudioFrame(packet []byte) {
	if len(packet) == 0 {
		return
	}
	cp := make([]byte, len(packet))
	copy(cp, packet)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	msg := wsOutMsg{binary: true, data: cp}
	select {
	case c.audioCh <- msg:
	default:
		select {
		case <-c.audioCh:
		default:
		}
		select {
		case c.audioCh <- msg:
		default:
		}
	}
}

func (c *wsV8Client) Close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		close(c.done)
		c.mu.Unlock()
	})
}

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(_ *http.Request) bool { return true },
}

func handleWSV8(
	w http.ResponseWriter,
	r *http.Request,
	broadcaster *V8Broadcaster,
	injector *XInputInjector,
	watcher *XWatcher,
	semanticBridge *SemanticBridge,
) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("v8-ws: upgrade error: %v", err)
		return
	}
	defer conn.Close()

	if err := ApplySocketQoS(conn.NetConn()); err != nil {
		log.Printf("v8-ws: socket QoS (TCP_NODELAY/AF41) warning: %v", err)
	}

	clientID := broadcaster.NextClientID()
	client := newWSV8Client(clientID, func() {
		broadcaster.RequestKeyframe()
	})
	defer client.Close()

	hello, _ := json.Marshal(broadcaster.BuildHello())
	client.SendText(string(hello))

	broadcaster.AddClient(client)
	defer broadcaster.RemoveClient(client)

	if watcher != nil {
		watcher.SubscribeText(client)
		defer watcher.UnsubscribeText(client)
	}
	if semanticBridge != nil {
		semanticBridge.Subscribe(client)
		defer semanticBridge.Unsubscribe(client)
	}
	if audioBroadcaster := broadcaster.AudioBroadcaster(); audioBroadcaster != nil {
		audioBroadcaster.Subscribe(clientID, client)
		defer audioBroadcaster.Unsubscribe(clientID)
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		writeMsg := func(msg wsOutMsg) bool {
			mt := websocket.TextMessage
			if msg.binary {
				mt = websocket.BinaryMessage
			}
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := conn.WriteMessage(mt, msg.data); err != nil {
				_ = conn.Close()
				return false
			}
			return true
		}
		for {
			select {
			case msg := <-client.ctrlCh:
				if !writeMsg(msg) {
					return
				}
				continue
			default:
			}
			select {
			case msg := <-client.ctrlCh:
				if !writeMsg(msg) {
					return
				}
			case msg := <-client.audioCh:
				if !writeMsg(msg) {
					return
				}
			case msg := <-client.ch:
				if !writeMsg(msg) {
					return
				}
			case <-client.done:
				return
			}
		}
	}()

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var ev InputEvent
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		if ev.Type == "ping" {
			if raw, err := json.Marshal(wsPongMessage{Type: "pong", Ts: ev.TS, ScrollAck: true}); err == nil {
				client.SendText(string(raw))
			}
			continue
		}
		handleClientMessage(broadcaster, injector, semanticBridge, clientID, ev)
	}

	if injector != nil {
		injector.ReleaseAll()
	}
	client.Close()
	<-writerDone
}

func handleClientMessage(
	broadcaster *V8Broadcaster,
	injector *XInputInjector,
	semanticBridge *SemanticBridge,
	clientID uint64,
	ev InputEvent,
) {
	switch ev.Type {
	case "ack":
		ep := ev.Epoch
		if ep == 0 {
			ep = ev.EpochAlt
		}
		if broadcaster != nil {
			broadcaster.OnClientFrameAck(clientID, ep, ev.Fid)
		}
		return

	case "nack":
		if broadcaster != nil {
			broadcaster.RequestRecovery(clientID, ev.EffectiveAckedFid())
		}
		return

	case "kf":
		if broadcaster != nil {
			ackedFid := ev.EffectiveAckedFid()
			if !ev.Force && ackedFid > 0 && broadcaster.IntraRefresh() {
				broadcaster.RequestRecovery(clientID, ackedFid)
			} else {
				broadcaster.RequestKeyframe()
			}
		}
		return

	case "caps", "client_hello":
		if broadcaster != nil {
			if supports444, ok := ev.Negotiates444(); ok {
				broadcaster.SetClientCaps(clientID, supports444)
			}
		}
		return

	case "pause":
		if broadcaster != nil {
			broadcaster.SetClientPaused(clientID, true)
		}
		return

	case "resume":
		if broadcaster != nil {
			broadcaster.SetClientPaused(clientID, false)
		}
		return

	case "resize":
		if broadcaster != nil {
			if rw, rh := ev.ResizeDimensions(); rw > 0 && rh > 0 {
				nw, nh := broadcaster.RequestResize(rw, rh)
				if injector != nil && nw > 0 && nh > 0 {
					injector.SetSize(nw, nh)
				}
			}
		}
		return

	case "clip":
		if broadcaster != nil {
			if txt := ev.ClipboardText(); txt != "" {
				_ = broadcaster.SetClipboard(txt)
			}
		}
		return

	case "m":
		if injector != nil {
			injector.Move(ev.X, ev.Y)
		}
		if semanticBridge != nil {
			semanticBridge.UpdatePointerNorm(ev.X, ev.Y)
		}

	case "b":
		if injector != nil {
			injector.Button(ev.Button, ev.Down, ev.X, ev.Y)
		}
		if semanticBridge != nil {
			semanticBridge.NotifyInputActivity()
		}

	case "w":
		if injector != nil {
			injector.Wheel(int(math.Round(ev.DX)), int(math.Round(ev.DY)))
		}

	case "wp":
		if injector != nil {
			injector.WheelPixels(ev.X > 0 || ev.Y > 0, ev.X, ev.Y, ev.DX, ev.DY)
		}
		if semanticBridge != nil {
			semanticBridge.NotifyInputActivity()
		}
		if broadcaster != nil {
			if seq := ev.EffectiveScrollSeq(); seq > 0 {
				broadcaster.RecordPendingScroll(clientID, seq, ev.DX, ev.DY)
			}
		}

	case "k":
		if injector != nil {
			injector.Key(ev.Keysym, ev.Down)
		}
		if semanticBridge != nil {
			semanticBridge.NotifyInputActivity()
		}

	case "paste":
		if injector != nil {
			injector.Paste(ev.Text)
		}

	case "release":
		if injector != nil {
			injector.ReleaseAll()
		}

	default:
		return
	}

	if broadcaster != nil {
		broadcaster.NotifyActivity()
	}
}
