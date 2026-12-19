package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jedafe/terminu/internal/config"
)

// §10 cross-origin browser embedding contract — the TU_ALLOWED_ORIGINS
// allowlist drives credentialed-CORS emission exactly as it gates WS
// upgrades and mutating origin checks. Empty allowlist = same-origin
// only, no CORS headers ever.

func corsTestServer(origins []string) (*Server, http.Handler) {
	s := &Server{cfg: &config.Config{AllowedOrigins: origins}}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return s, s.corsMiddleware(next)
}

func TestCORSPreflightAllowedOrigin(t *testing.T) {
	_, h := corsTestServer([]string{"https://control.japa.to"})
	r := httptest.NewRequest(http.MethodOptions, "/api/sessions", nil)
	r.Header.Set("Origin", "https://control.japa.to")
	r.Header.Set("Access-Control-Request-Method", "POST")
	r.Header.Set("Access-Control-Request-Headers", "content-type")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)

	if rr.Code != http.StatusNoContent {
		t.Fatalf("preflight status: got %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "https://control.japa.to" {
		t.Errorf("ACAO: got %q", got)
	}
	if got := rr.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Errorf("ACAC: got %q", got)
	}
	if got := rr.Header().Get("Access-Control-Allow-Methods"); got == "" {
		t.Error("preflight must carry Allow-Methods")
	}
	if got := rr.Header().Get("Access-Control-Allow-Headers"); got != "content-type" {
		t.Errorf("Allow-Headers echo: got %q", got)
	}
}

func TestCORSActualRequestAllowedOrigin(t *testing.T) {
	_, h := corsTestServer([]string{"https://control.japa.to"})
	r := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	r.Header.Set("Origin", "https://control.japa.to")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)

	if rr.Code != http.StatusOK {
		t.Fatalf("actual request must pass through: got %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "https://control.japa.to" {
		t.Errorf("ACAO on actual request: got %q", got)
	}
}

func TestCORSRejectsUnlistedOrigin(t *testing.T) {
	_, h := corsTestServer([]string{"https://control.japa.to"})
	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		r := httptest.NewRequest(method, "/api/sessions", nil)
		r.Header.Set("Origin", "https://evil.example.com")
		r.Header.Set("Access-Control-Request-Method", "POST")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)

		if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s unlisted origin must receive no ACAO: got %q", method, got)
		}
		if method == http.MethodOptions && rr.Code == http.StatusNoContent {
			t.Error("unlisted preflight must not be middleware-answered")
		}
	}
}

func TestCORSEmptyAllowlistEmitsNothing(t *testing.T) {
	_, h := corsTestServer(nil)
	r := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	r.Header.Set("Origin", "https://control.japa.to")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)

	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("empty allowlist must emit no CORS headers: got %q", got)
	}
}

func TestCORSWildcardEchoesOrigin(t *testing.T) {
	_, h := corsTestServer([]string{"*"})
	r := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	r.Header.Set("Origin", "https://anything.example.com")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)

	// Credentialed CORS forbids a literal `*` — the echo is the only
	// working wildcard shape, documented as exactly as dangerous as the
	// wildcard on the other two gates.
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "https://anything.example.com" {
		t.Errorf("wildcard must echo request origin: got %q", got)
	}
}

func TestCORSNoOriginHeaderPassesClean(t *testing.T) {
	_, h := corsTestServer([]string{"https://control.japa.to"})
	r := httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)

	if rr.Code != http.StatusOK {
		t.Fatalf("non-browser request must pass through: got %d", rr.Code)
	}
	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("origin-less request must receive no ACAO: got %q", got)
	}
}

func TestCORSNonPreflightOptionsFallsThrough(t *testing.T) {
	_, h := corsTestServer([]string{"https://control.japa.to"})
	// OPTIONS without Access-Control-Request-Method is not a preflight —
	// it must reach the router, not be middleware-answered.
	r := httptest.NewRequest(http.MethodOptions, "/api/sessions", nil)
	r.Header.Set("Origin", "https://control.japa.to")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, r)

	if rr.Code != http.StatusOK {
		t.Fatalf("non-preflight OPTIONS must fall through: got %d", rr.Code)
	}
}
