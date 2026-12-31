package webui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesEmbeddedViewerAssets(t *testing.T) {
	h := Handler()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("GET / content-type = %q, want text/html", ct)
	}
	if !strings.Contains(rec.Body.String(), "/pulse-video-client.js") {
		t.Fatalf("GET / missing /pulse-video-client.js reference")
	}
	for _, needle := range []string{"warpBtn", "echoBtn", "hudTransport", "muteBtn", "clipBtn", "__pulseGpuStats"} {
		if !strings.Contains(rec.Body.String(), needle) {
			t.Fatalf("GET / missing %q", needle)
		}
	}

	for _, asset := range []struct {
		path   string
		needle string
	}{
		{"/pulse-video-client.js", "PulseVideoClient"},
		{"/pulse-video-worker.js", "PulseTransportLadder"},
		{"/pulse-audio-worklet.js", "pulse-audio-processor"},
		{"/pulse-viewer.js", "pulse-viewer"},
	} {
		recA := httptest.NewRecorder()
		h.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, asset.path, nil))
		if recA.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", asset.path, recA.Code)
		}
		if ct := recA.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
			t.Fatalf("GET %s content-type = %q, want javascript", asset.path, ct)
		}
		if !strings.Contains(recA.Body.String(), asset.needle) {
			t.Fatalf("GET %s missing %q", asset.path, asset.needle)
		}
	}

	reqWasm := httptest.NewRequest(http.MethodGet, "/pulse-fec.wasm", nil)
	recWasm := httptest.NewRecorder()
	h.ServeHTTP(recWasm, reqWasm)
	if recWasm.Code != http.StatusOK {
		t.Fatalf("GET /pulse-fec.wasm status = %d, want 200", recWasm.Code)
	}
	if ct := recWasm.Header().Get("Content-Type"); ct != "application/wasm" {
		t.Fatalf("GET /pulse-fec.wasm content-type = %q, want application/wasm", ct)
	}
	if recWasm.Body.Len() != 12657 {
		t.Fatalf("GET /pulse-fec.wasm length = %d, want 12657", recWasm.Body.Len())
	}
	if !bytes.HasPrefix(recWasm.Body.Bytes(), []byte{0x00, 'a', 's', 'm'}) {
		t.Fatalf("GET /pulse-fec.wasm missing wasm magic header")
	}

	req404 := httptest.NewRequest(http.MethodGet, "/missing.txt", nil)
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("GET /missing.txt status = %d, want 404", rec404.Code)
	}
}
