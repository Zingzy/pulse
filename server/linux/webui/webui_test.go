package webui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHandlerServesEmbeddedAssets(t *testing.T) {
	h := Handler()
	cases := []struct {
		path string
		ct   string
		want []byte
	}{
		{"/", "text/html; charset=utf-8", IndexHTML},
		{"/index.html", "text/html; charset=utf-8", IndexHTML},
		{"/pulse-video-worker.js", "application/javascript; charset=utf-8", WorkerJS},
		{"/pulse-video-client.js", "application/javascript; charset=utf-8", ClientJS},
		{"/pulse-audio-worklet.js", "application/javascript; charset=utf-8", AudioWorkletJS},
		{"/pulse-viewer.js", "application/javascript; charset=utf-8", ViewerComponentJS},
		{"/pulse-fec.wasm", "application/wasm", FecWasm},
	}

	for _, tc := range cases {
		if len(tc.want) == 0 {
			t.Fatalf("embedded asset %s is empty", tc.path)
		}
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", tc.path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); got != tc.ct {
			t.Fatalf("GET %s: Content-Type = %q, want %q", tc.path, got, tc.ct)
		}
		if !bytes.Equal(rec.Body.Bytes(), tc.want) {
			t.Fatalf("GET %s: body mismatch (got %d bytes, want %d)", tc.path, rec.Body.Len(), len(tc.want))
		}

		headReq := httptest.NewRequest(http.MethodHead, tc.path, nil)
		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, headReq)
		if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
			t.Fatalf("HEAD %s: status=%d bodyLen=%d", tc.path, headRec.Code, headRec.Body.Len())
		}
	}

	notFound := httptest.NewRecorder()
	h.ServeHTTP(notFound, httptest.NewRequest(http.MethodGet, "/missing", nil))
	if notFound.Code != http.StatusNotFound {
		t.Fatalf("GET /missing: status = %d, want 404", notFound.Code)
	}
}
