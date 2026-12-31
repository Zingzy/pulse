package main

import (
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"pulse-v8-gpu/webui"
)

const (
	wsClientQueueCap = 64
	wsWriteTimeout   = 2 * time.Second
)

type wsOutMsg struct {
	binary bool
	data   []byte
}

type wsV8Client struct {
	id        uint64
	ch        chan wsOutMsg
	needKey   bool
	paused    bool
	curEpoch  uint32
	mu        sync.Mutex
	closed    bool
	closeOnce sync.Once
	onResync  func()
}

func newWSV8Client(id uint64, onResync func()) *wsV8Client {
	return &wsV8Client{
		id:       id,
		ch:       make(chan wsOutMsg, wsClientQueueCap),
		needKey:  true,
		onResync: onResync,
	}
}

func (c *wsV8Client) ClientID() uint64 {
	return c.id
}

func (c *wsV8Client) SendFrame(packet []byte, epoch uint32, isKey bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.paused {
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

var (
	_ V8FrameSink    = (*wsV8Client)(nil)
	_ V8BinarySink   = (*wsV8Client)(nil)
	_ V8PausableSink = (*wsV8Client)(nil)
)

func (c *wsV8Client) SetPaused(paused bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.paused = paused
	c.needKey = true
	if paused {
		for {
			select {
			case <-c.ch:
			default:
				return
			}
		}
	}
}

func (c *wsV8Client) SendBinary(data []byte) {
	if len(data) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.ch <- wsOutMsg{binary: true, data: data}:
	default:
	}
}

func (c *wsV8Client) SendText(text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.ch <- wsOutMsg{binary: false, data: []byte(text)}:
	default:
	}
}

func (c *wsV8Client) Close() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		close(c.ch)
		c.mu.Unlock()
	})
}

var wsUpgrader = websocket.Upgrader{
	CheckOrigin: func(_ *http.Request) bool { return true },
}

type httpMuxOptions struct {
	auth     *TokenAuth
	wtServer *WebTransportV8Server
}

// HTTPMuxOption configures optional auth and WebTransport integration on NewHTTPMux.
type HTTPMuxOption func(*httpMuxOptions)

// WithAuth enforces constant-time token authentication on protected routes while leaving /health public.
func WithAuth(auth *TokenAuth) HTTPMuxOption {
	return func(o *httpMuxOptions) {
		o.auth = auth
	}
}

// WithWebTransport mounts /wt-info, /wt-cert-hash, and /wt-punch backed by the active QUIC WebTransport server.
func WithWebTransport(wt *WebTransportV8Server) HTTPMuxOption {
	return func(o *httpMuxOptions) {
		o.wtServer = wt
	}
}

func NewHTTPMux(broadcaster *V8Broadcaster, injector InputInjector, opts ...HTTPMuxOption) *http.ServeMux {
	var cfg httpMuxOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	auth := cfg.auth
	if auth == nil {
		auth = NewDisabledAuth()
	}

	mux := http.NewServeMux()

	// Public health probes (never gated by token auth).
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":      true,
			"status":  "ok",
			"engine":  "v8-gpu-hw",
			"version": PulseVersion,
		})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})

	// Embedded WebUI: public static viewer SDK assets load without auth for cross-origin
	// iframes, while / and /index.html remain authenticated and set the pulse_token cookie.
	uiHandler := webui.Handler()
	authedUI := auth.Wrap(uiHandler, true)
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && isPublicStaticAssetPath(r.URL.Path) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			uiHandler.ServeHTTP(w, r)
			return
		}
		authedUI.ServeHTTP(w, r)
	}))

	statsHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(broadcaster.Stats())
	})
	mux.Handle("/stats", auth.Wrap(statsHandler, false))
	mux.Handle("/api/stats", auth.Wrap(statsHandler, false))

	waitHandler := http.HandlerFunc(broadcaster.WaitTracker().HandleWait)
	mux.Handle("/wait", auth.Wrap(waitHandler, false))
	mux.Handle("/api/wait", auth.Wrap(waitHandler, false))

	clipHandler := handleClipboardHTTP(broadcaster)
	mux.Handle("/clipboard", auth.Wrap(clipHandler, false))
	mux.Handle("/api/clipboard", auth.Wrap(clipHandler, false))

	wtInfoHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.wtServer == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Cache-Control", "no-store")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":       false,
				"disabled": true,
				"enabled":  false,
			})
			return
		}
		cfg.wtServer.HandleWTInfo(w, r)
	})
	wtInfoRoute := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			wtInfoHandler.ServeHTTP(w, r)
			return
		}
		auth.Wrap(wtInfoHandler, false).ServeHTTP(w, r)
	})
	mux.Handle("/wt-info", wtInfoRoute)
	mux.Handle("/wt-cert-hash", wtInfoRoute)

	wtPunchHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.wtServer == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
			w.Header().Set("Cache-Control", "no-store")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    false,
				"error": "webtransport_disabled",
			})
			return
		}
		cfg.wtServer.HandlePunch(w, r)
	})
	mux.Handle("/wt-punch", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			wtPunchHandler.ServeHTTP(w, r)
			return
		}
		auth.Wrap(wtPunchHandler, false).ServeHTTP(w, r)
	}))

	// Gate any unknown /api/* route behind auth before returning 404.
	mux.Handle("/api/", auth.WrapFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}, false))

	mux.Handle("/ws", auth.WrapFunc(func(w http.ResponseWriter, r *http.Request) {
		handleWSV8(w, r, broadcaster, injector)
	}, false))

	return mux
}

func handleClipboardHTTP(broadcaster *V8Broadcaster) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet:
			text, err := broadcaster.ClipboardText()
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"clipboard_read_failed"}` + "\n"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"text": text})
		case http.MethodPost, http.MethodPut:
			body, err := io.ReadAll(io.LimitReader(r.Body, maxClipboardBytes+4096))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_body"}` + "\n"))
				return
			}
			var payload struct {
				Text *string `json:"text"`
				Clip *string `json:"clip"`
			}
			text := ""
			if json.Unmarshal(body, &payload) == nil && (payload.Text != nil || payload.Clip != nil) {
				if payload.Text != nil {
					text = *payload.Text
				} else {
					text = *payload.Clip
				}
			} else {
				text = string(body)
			}
			text = truncateClipboardUTF8(text, maxClipboardBytes)
			if err := broadcaster.SetClipboard(text); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"clipboard_write_failed"}` + "\n"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "bytes": len(text)})
		default:
			w.Header().Set("Allow", "GET, POST, PUT")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = w.Write([]byte(`{"error":"method_not_allowed"}` + "\n"))
		}
	}
}

func handleWSV8(
	w http.ResponseWriter,
	r *http.Request,
	broadcaster *V8Broadcaster,
	injector InputInjector,
) {
	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("pulse-v8-gpu: ws upgrade error: %v", err)
		return
	}
	defer conn.Close()

	if err := ApplySocketQoS(conn.NetConn()); err != nil {
		log.Printf("pulse-v8-gpu: socket QoS (TCP_NODELAY/AF41) warning: %v", err)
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

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for msg := range client.ch {
			mt := websocket.TextMessage
			if msg.binary {
				mt = websocket.BinaryMessage
			}
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
			if err := conn.WriteMessage(mt, msg.data); err != nil {
				_ = conn.Close()
				return
			}
		}
	}()

	for {
		mt, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if mt == websocket.BinaryMessage {
			if ev, ok := ParseBinaryInputMessage(data); ok {
				handleClientMessage(broadcaster, injector, client, ev)
			}
			continue
		}
		var ev InputEvent
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		handleClientMessage(broadcaster, injector, client, ev)
	}

	if injector != nil {
		injector.ReleaseAll()
	}
	client.Close()
	<-writerDone
}

func handleClientMessage(
	broadcaster *V8Broadcaster,
	injector InputInjector,
	client V8FrameSink,
	ev InputEvent,
) {
	var clientID uint64
	if client != nil {
		clientID = client.ClientID()
	}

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

	case "kf", "nack":
		if broadcaster != nil {
			broadcaster.RequestKeyframe()
		}
		return

	case "pause":
		if ps, ok := client.(V8PausableSink); ok {
			ps.SetPaused(true)
		}
		if broadcaster != nil {
			broadcaster.PauseClient(clientID)
		}
		return

	case "resume":
		if ps, ok := client.(V8PausableSink); ok {
			ps.SetPaused(false)
		}
		if broadcaster != nil {
			broadcaster.ResumeClient(clientID)
		}
		return

	case "resize":
		if broadcaster != nil {
			rw, rh := ev.ResizeDimensions()
			broadcaster.HandleClientResize(clientID, rw, rh)
		}
		return

	case "caps":
		if broadcaster != nil {
			broadcaster.HandleClientCaps(clientID, ev.H264444, ev.HEVC444)
		}
		return

	case "ping":
		if client != nil {
			client.SendText(BuildPongJSON(ev.TS))
		}
		return

	case "clip":
		if broadcaster != nil {
			if txt := ev.ClipboardText(); txt != "" {
				_ = broadcaster.SetClipboardFromClient(clientID, txt)
			}
		}
		return

	case "m":
		if injector != nil {
			injector.Move(ev.X, ev.Y)
		}

	case "b":
		if injector != nil {
			injector.Button(ev.Button, ev.Down, ev.X, ev.Y)
		}

	case "w":
		if injector != nil {
			injector.Wheel(int(math.Round(ev.DX)), int(math.Round(ev.DY)))
		}
		if broadcaster != nil {
			broadcaster.EchoScrollAck(client, ev)
		} else if client != nil && ev.EffectiveScrollSeq() > 0 {
			client.SendText(BuildScrollAckJSON(ev.EffectiveScrollSeq(), ev.DX, ev.DY))
		}

	case "wp":
		if injector != nil {
			injector.WheelPixels(ev.X > 0 || ev.Y > 0, ev.X, ev.Y, ev.DX, ev.DY)
		}
		if broadcaster != nil {
			broadcaster.EchoScrollAck(client, ev)
		} else if client != nil && ev.EffectiveScrollSeq() > 0 {
			client.SendText(BuildScrollAckJSON(ev.EffectiveScrollSeq(), ev.DX, ev.DY))
		}

	case "k":
		if injector != nil {
			injector.Key(ev.Keysym, ev.Down)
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
