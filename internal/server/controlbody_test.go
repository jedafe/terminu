package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/10-api-ws-contracts.md — control-plane JSON bodies
// are uniformly capped at 64 KiB. Over-cap bodies must never decode into
// memory before authorization runs; the honest verdict is 413
// request_too_large, never a smeared malformed-JSON shape.

func newCapTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	q := gen.New(d)
	if _, err := q.CreateUser(ctx, gen.CreateUserParams{
		Username: "admin", PasswordHash: auth.HashPassword("pass"), Role: "admin",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	s := &Server{
		cfg:      &config.Config{},
		q:        q,
		auth:     auth.New(q, "test-session-secret"),
		mux:      http.NewServeMux(),
		throttle: loginThrottle{fails: map[string][]time.Time{}},
	}
	s.routes()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

// TestControlBodyCapOversizedRefused — the exploit shape: an unauthenticated
// POST to login carrying a body far over the cap must be refused with the
// registered 413 verdict, never decoded into memory.
func TestControlBodyCapOversizedRefused(t *testing.T) {
	srv := newCapTestServer(t)
	huge := `{"username":"` + strings.Repeat("x", controlMaxBodyBytes) + `","password":"y"}`
	res, err := http.Post(srv.URL+"/api/auth/login", "application/json", strings.NewReader(huge))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", res.StatusCode)
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(res.Body).Decode(&env); err != nil {
		t.Fatalf("envelope decode: %v", err)
	}
	if env.Error.Code != "request_too_large" {
		t.Fatalf("code = %q, want request_too_large", env.Error.Code)
	}
}

// TestControlBodyCapLegitimatePassing — the cap must never reject the
// legitimate shape: ordinary credentials decode and authenticate normally.
func TestControlBodyCapLegitimatePassing(t *testing.T) {
	srv := newCapTestServer(t)
	body := `{"username":"admin","password":"pass"}`
	res, err := http.Post(srv.URL+"/api/auth/login", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 — the cap must not reject legitimate control shapes", res.StatusCode)
	}
}

// TestControlBodyCapMalformedHonest — malformed JSON under the cap keeps
// its 400 shape: the two failure classes stay distinct.
func TestControlBodyCapMalformedHonest(t *testing.T) {
	srv := newCapTestServer(t)
	res, err := http.Post(srv.URL+"/api/auth/login", "application/json", strings.NewReader(`{"username":`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", res.StatusCode)
	}
}

// TestControlBodyCapBoundary — a body exactly at the cap boundary: the
// JSON value inside the cap must decode; the cap counts bytes, not intent.
func TestControlBodyCapBoundary(t *testing.T) {
	srv := newCapTestServer(t)
	// construct a body whose total length is exactly controlMaxBodyBytes:
	// valid JSON, oversized username — must reach the handler and fail on
	// credential truth (401), not on size.
	pad := controlMaxBodyBytes - len(`{"username":"","password":"pass"}`)
	body := `{"username":"` + strings.Repeat("x", pad) + `","password":"pass"}`
	if int64(len(body)) != controlMaxBodyBytes {
		t.Fatalf("test construction: len = %d, want %d", len(body), controlMaxBodyBytes)
	}
	req, err := http.NewRequest("POST", srv.URL+"/api/auth/login", bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusRequestEntityTooLarge {
		t.Fatal("at-cap body refused — the cap must admit exactly-cap-sized bodies")
	}
	if res.StatusCode != http.StatusOK {
		// unknown username → 401 is the credential-truth verdict, proving decode ran
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401 or 200 — evidence the body decoded", res.StatusCode)
		}
	}
}
