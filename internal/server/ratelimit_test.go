package server

import (
	"net/http"
	"testing"

	"github.com/jedafe/terminu/internal/config"
)

func req(remote, xff string) *http.Request {
	r, _ := http.NewRequest("GET", "/api/sessions", nil)
	r.RemoteAddr = remote
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	return r
}

// The proxy-topology contract (§12): behind a reverse proxy every
// request's direct peer is the proxy, so keying on it alone collapses
// all users into one bucket — a self-DoS. TU_TRUSTED_PROXY restores
// per-client keying without opening spoofing for direct peers.
func TestClientIPTrustedProxy(t *testing.T) {
	trust := parseProxyTrust("loopback,10.0.0.0/8")

	// Trusted proxy peer → last XFF entry is the client.
	if got := clientIP(req("127.0.0.1:1234", "1.2.3.4"), trust); got != "1.2.3.4" {
		t.Errorf("trusted single: got %q", got)
	}
	// Client-spoofed leading entries are noise; the trusted proxy's own
	// append (the last entry) is the real client.
	if got := clientIP(req("10.0.0.2:1234", "9.9.9.9, 1.2.3.4"), trust); got != "1.2.3.4" {
		t.Errorf("trusted chained: got %q", got)
	}
	// Direct untrusted peer → XFF ignored entirely.
	if got := clientIP(req("8.8.8.8:1234", "1.2.3.4"), trust); got != "8.8.8.8" {
		t.Errorf("untrusted must ignore xff: got %q", got)
	}
	// No trust configured → always the direct peer (pre-fix behavior).
	if got := clientIP(req("127.0.0.1:1234", "1.2.3.4"), parseProxyTrust("")); got != "127.0.0.1" {
		t.Errorf("empty trust: got %q", got)
	}
	// Trusted peer but no header → fall back to the peer.
	if got := clientIP(req("127.0.0.1:1234", ""), trust); got != "127.0.0.1" {
		t.Errorf("no header fallback: got %q", got)
	}
}

func TestParseProxyTrust(t *testing.T) {
	pt := parseProxyTrust(" 192.168.1.1 , 10.0.0.0/8 ,loopback,garbage,, ::1 ")
	for _, ip := range []string{"192.168.1.1", "10.44.2.9", "127.0.0.1", "::1"} {
		if !pt.trusted(ip) {
			t.Errorf("%s should be trusted", ip)
		}
	}
	for _, ip := range []string{"192.168.1.2", "11.0.0.1", "8.8.8.8"} {
		if pt.trusted(ip) {
			t.Errorf("%s should NOT be trusted", ip)
		}
	}
}

func TestPromptBuilderAssembleUsesReadTierDespitePost(t *testing.T) {
	s := &Server{cfg: &config.Config{RateReadPerMin: 2, RateMutatePerMin: 1}}
	calls := 0
	h := s.rateLimitMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	for i := 0; i < 2; i++ {
		r, _ := http.NewRequest(http.MethodPost, "/api/prompt-builder/assemble", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		w := &statusRecorder{header: http.Header{}, status: http.StatusOK}
		h.ServeHTTP(w, r)
		if w.status != http.StatusOK {
			t.Fatalf("assemble request %d status = %d", i+1, w.status)
		}
	}
	if calls != 2 {
		t.Fatalf("handler calls = %d", calls)
	}
}

type statusRecorder struct {
	header http.Header
	status int
}

func (r *statusRecorder) Header() http.Header         { return r.header }
func (r *statusRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *statusRecorder) WriteHeader(status int)      { r.status = status }
