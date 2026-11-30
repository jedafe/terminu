package server

import (
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func staticFS() fstest.MapFS {
	return fstest.MapFS{
		"a.js":      &fstest.MapFile{Data: []byte("plain-js"), Mode: 0o644},
		"a.js.gz":   &fstest.MapFile{Data: []byte("gzip-js"), Mode: 0o644},
		"wasm.wasm": &fstest.MapFile{Data: []byte("plain-wasm"), Mode: 0o644},
	}
}

func staticRequest(t *testing.T, fsys fs.FS, target, acceptEncoding string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	rec := httptest.NewRecorder()
	serveStatic(fsys).ServeHTTP(rec, req)
	return rec
}

func TestStaticServesGzipVariantWhenAccepted(t *testing.T) {
	rec := staticRequest(t, staticFS(), "/a.js", "br, gzip")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q", got)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("Vary = %q", got)
	}
	body, _ := io.ReadAll(rec.Result().Body)
	if string(body) != "gzip-js" {
		t.Fatalf("body = %q", body)
	}
}

func TestStaticFallsBackWithoutAcceptEncoding(t *testing.T) {
	rec := staticRequest(t, staticFS(), "/a.js", "")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("unexpected Content-Encoding %q", got)
	}
	body, _ := io.ReadAll(rec.Result().Body)
	if string(body) != "plain-js" {
		t.Fatalf("body = %q", body)
	}
}

func TestStaticFallsBackWhenNoGzipSibling(t *testing.T) {
	rec := staticRequest(t, staticFS(), "/wasm.wasm", "gzip")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("unexpected Content-Encoding %q", got)
	}
	body, _ := io.ReadAll(rec.Result().Body)
	if string(body) != "plain-wasm" {
		t.Fatalf("body = %q", body)
	}
}

func TestStaticAcceptEncodingIsTokenAware(t *testing.T) {
	rec := staticRequest(t, staticFS(), "/a.js", "xgzip, deflate")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("substring match leaked: Content-Encoding %q", got)
	}
}
