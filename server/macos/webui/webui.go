package webui

import (
	_ "embed"
	"net/http"
)

//go:embed index.html
var IndexHTML []byte

//go:embed pulse-video-worker.js
var WorkerJS []byte

//go:embed pulse-video-client.js
var ClientJS []byte

//go:embed pulse-audio-worklet.js
var AudioWorkletJS []byte

//go:embed pulse-viewer.js
var ViewerComponentJS []byte

//go:embed pulse-fec.wasm
var FecWasm []byte

func serveAsset(contentType string, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}
}

// Handler serves the unified Pulse WebCodecs viewer, canonical client SDK, and embedded Blood Cauchy FEC WASM.
func Handler() http.Handler {
	mux := http.NewServeMux()
	serveIndex := serveAsset("text/html; charset=utf-8", IndexHTML)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		serveIndex(w, r)
	})
	mux.HandleFunc("/pulse-video-worker.js", serveAsset("application/javascript; charset=utf-8", WorkerJS))
	mux.HandleFunc("/pulse-video-client.js", serveAsset("application/javascript; charset=utf-8", ClientJS))
	mux.HandleFunc("/pulse-audio-worklet.js", serveAsset("application/javascript; charset=utf-8", AudioWorkletJS))
	mux.HandleFunc("/pulse-viewer.js", serveAsset("application/javascript; charset=utf-8", ViewerComponentJS))
	mux.HandleFunc("/pulse-fec.wasm", serveAsset("application/wasm", FecWasm))
	return mux
}
