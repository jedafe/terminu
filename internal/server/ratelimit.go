// Ref: .teos/sections/10-api-ws-contracts.md — rate-limit tiers. Login
// has its own credential-stuffing throttle; this is the per-IP tier
// limiter for the rest of the control plane. The terminal data plane
// (ws input/output) is exempt by design — never rate-limit it below
// usability.
package server

import (
	"net"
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

// proxyTrust is the parsed TU_TRUSTED_PROXY knob: which direct peers
// may vouch for client IPs via X-Forwarded-For. Without it the limiter
// keys on the proxy's own address — every user sharing one bucket,
// which is a self-inflicted DoS behind the reference reverse-proxy
// deployment, not an abuse ceiling.
type proxyTrust struct {
	cidrs    []*net.IPNet
	loopback bool
}

func parseProxyTrust(spec string) *proxyTrust {
	pt := &proxyTrust{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case part == "loopback":
			pt.loopback = true
		case strings.Contains(part, "/"):
			if _, cidr, err := net.ParseCIDR(part); err == nil {
				pt.cidrs = append(pt.cidrs, cidr)
			}
		default:
			if ip := net.ParseIP(part); ip != nil {
				bits := 32
				if ip.To4() == nil {
					bits = 128
				}
				pt.cidrs = append(pt.cidrs, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			}
		}
	}
	return pt
}

func (pt *proxyTrust) trusted(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	if pt.loopback && ip.IsLoopback() {
		return true
	}
	for _, cidr := range pt.cidrs {
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

func remoteIP(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return host
}

// clientIP is the rate-limit/throttle key: the real client when the
// direct peer is a trusted proxy, else the direct peer. XFF entries are
// appended by each proxy hop, so the LAST entry is the one the trusted
// proxy itself added — the client as that proxy saw it. (Earlier entries
// are client-spoofable noise the proxy faithfully forwarded.)
func clientIP(r *http.Request, pt *proxyTrust) string {
	host := remoteIP(r)
	if pt != nil && pt.trusted(host) {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
				return last
			}
		}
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
		// §14: assemble is POST only because it carries a JSON document; it
		// executes nothing and mutates nothing, so the catalog classifies it
		// as read-tier despite the method.
		if r.Method == http.MethodPost && r.URL.Path == "/api/prompt-builder/assemble" {
			lim = read
		}
		if !lim.allow(clientIP(r, s.proxyTrust())) {
			writeErr(w, 429, "rate_limited", "tier limit exceeded — try again shortly")
			return
		}
		next.ServeHTTP(w, r)
	})
}
