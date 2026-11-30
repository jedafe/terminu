package server

import (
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

// Ref: .teos/roadmaps/ROADMAP-V1.md 4.04 — the release surface check for
// GET /api/audit: authenticated admins can read it, everyone else cannot.
func TestAuditRouteAccess(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	q := gen.New(d)
	for _, u := range []struct{ name, role, pass string }{
		{"admin", "admin", "admin-pass"},
		{"operator", "operator", "operator-pass"},
	} {
		if _, err := q.CreateUser(ctx, gen.CreateUserParams{
			Username: u.name, PasswordHash: auth.HashPassword(u.pass), Role: u.role,
		}); err != nil {
			t.Fatalf("create %s: %v", u.name, err)
		}
	}
	if err := q.WriteAudit(ctx, gen.WriteAuditParams{
		Actor: "admin", Action: "terminal.spawn", Target: "local", Argv: "/bin/sh /tmp", Result: "ok",
	}); err != nil {
		t.Fatalf("write audit: %v", err)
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
	defer srv.Close()

	get := func(cookie string) (int, []map[string]any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/audit", nil)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("get audit: %v", err)
		}
		defer res.Body.Close()
		var env struct {
			Data []map[string]any `json:"data"`
		}
		_ = json.NewDecoder(res.Body).Decode(&env)
		return res.StatusCode, env.Data
	}
	login := func(user, pass string) string {
		t.Helper()
		res, err := http.Post(srv.URL+"/api/auth/login", "application/json",
			strings.NewReader(`{"username":"`+user+`","password":"`+pass+`"}`))
		if err != nil {
			t.Fatalf("login %s: %v", user, err)
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("login %s: status %d", user, res.StatusCode)
		}
		for _, ck := range res.Cookies() {
			if ck.Name == auth.CookieName {
				return ck.Name + "=" + ck.Value
			}
		}
		t.Fatalf("login %s: no session cookie", user)
		return ""
	}

	if status, _ := get(""); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", status)
	}
	if status, _ := get(login("operator", "operator-pass")); status != http.StatusForbidden {
		t.Fatalf("operator status = %d, want 403", status)
	}
	status, rows := get(login("admin", "admin-pass"))
	if status != http.StatusOK {
		t.Fatalf("admin status = %d, want 200", status)
	}
	if len(rows) != 1 {
		t.Fatalf("audit rows = %#v, want one row", rows)
	}
	row := rows[0]
	if row["actor"] != "admin" || row["action"] != "terminal.spawn" || row["argv"] != "/bin/sh /tmp" || row["result"] != "ok" {
		t.Fatalf("audit row shape/content: %#v", row)
	}
}
