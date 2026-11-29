// Ref: .teos/sections/10-api-ws-contracts.md — rate-limit tiers. Login
// has its own credential-stuffing throttle; this is the per-IP tier
// limiter for the rest of the control plane. The terminal data plane
// (ws input/output) is exempt by design — never rate-limit it below
// usability.
package server

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// ipLimiter is a fixed-window per-IP counter: window resets each minute.
// Fixed-window is deliberately simple — the tiers are abuse ceilings,
// not precise shaping; a burst of 2× at a window edge is acceptable.
type ipLimiter struct {
	mu     sync.Mutex
	limit  int
	counts map[string]int
	window time.Time
}

func newIPLimiter(limit int) *ipLimiter {
	return &ipLimiter{limit: limit, counts: map[string]int{}, window: time.Now().Truncate(time.Minute)}
}

func clientIP(r *http.Request) string {
	// Direct peer only — X-Forwarded-For is caller-controlled and
	// Terminu's proxy topology is the operator's own concern (§12).
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host
}

// allow records one hit and reports whether it fits the tier.
func (l *ipLimiter) allow(ip string) bool {
	if l.limit <= 0 {
		return true // 0 disables the tier — catalogued escape hatch
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w := time.Now().Truncate(time.Minute)
	if w != l.window {
		l.window = w
		l.counts = map[string]int{} // window turnover drops all counters
	}
	l.counts[ip]++
	return l.counts[ip] <= l.limit
}

// rateLimitMiddleware applies the read/mutate tiers to /api traffic.
// WS routes are exempt (data plane). Login is exempt here — it has the
// stricter credential throttle.
func (s *Server) rateLimitMiddleware(next http.Handler) http.Handler {
	read := newIPLimiter(s.cfg.RateReadPerMin)
	mutate := newIPLimiter(s.cfg.RateMutatePerMin)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api/auth/login" {
			next.ServeHTTP(w, r)
			return
		}
		lim := read
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			lim = mutate
		}
		if !lim.allow(clientIP(r)) {
			writeErr(w, 429, "rate_limited", "tier limit exceeded — try again shortly")
			return
		}
		next.ServeHTTP(w, r)
	})
}
