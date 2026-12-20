//go:build linux

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/session"
)

// Viewer attach is read-only: output flows, but a binary input frame is an
// explicit fatal authorization failure and never reaches the shell. The
// side-effect file is the proof — websocket output timing cannot prove a
// negative once the socket closes.
func TestWsViewerInputNeverReachesPTY(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	mgr := session.NewManager(&config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, gen.New(d), session.NewEventBus())
	defer mgr.CloseAll()

	rec, err := mgr.Spawn(ctx, domain.SpawnRequest{Target: "local", Argv: []string{"/bin/bash"}})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	s := &Server{mgr: mgr, cfg: &config.Config{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/session/{id}", withTestPrincipal("viewer", s.wsSession))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/session/"+rec.ID, nil)
	if err != nil {
		t.Fatalf("viewer dial/attach must remain legal: %v", err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"attach","last_seq":0}`)); err != nil {
		t.Fatalf("attach: %v", err)
	}

	marker := filepath.Join(dir, "viewer-wrote")
	cmd := "printf pwned > " + marker + "\r"
	if err := c.Write(ctx, websocket.MessageBinary, []byte(cmd)); err != nil {
		t.Fatalf("input write: %v", err)
	}

	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	denied := false
	for !denied {
		_, data, err := c.Read(rctx)
		if err != nil {
			t.Fatalf("socket closed without explicit authorization error: %v", err)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "error" && m["code"] == "action_restricted" {
			denied = true
		}
	}
	// Give a vulnerable implementation ample time to execute the queued
	// canonical input, then prove the side effect absent.
	time.Sleep(400 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("viewer input reached shell — marker exists: %v", err)
	}
}

func TestTerminalInputAllowedRoles(t *testing.T) {
	for _, tc := range []struct {
		role string
		want bool
	}{
		{"admin", true}, {"operator", true}, {"viewer", false}, {"", false}, {"root", false},
	} {
		if got := terminalInputAllowed(&auth.Principal{Role: tc.role}); got != tc.want {
			t.Errorf("role %q: got %v want %v", tc.role, got, tc.want)
		}
	}
	if terminalInputAllowed(nil) {
		t.Fatal("nil principal allowed terminal input")
	}
}

// Role downgrade must propagate into an already-attached socket: the
// cadence re-resolution is authorization truth, not liveness. The pre-fix
// shape discarded the refreshed principal — a downgraded operator kept
// writing until the socket died. This test exercises the full production
// chain: real user row, real login token, cookie-authenticated upgrade,
// live role mutation in the users table.
func TestWsRoleDowngradeGatesLiveAttach(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	q := gen.New(d)
	if _, err := q.CreateUser(ctx, gen.CreateUserParams{
		Username: "op", PasswordHash: auth.HashPassword("op-pass"), Role: "operator",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	authSvc := auth.New(q, "test-session-secret")
	token, err := authSvc.Login(ctx, "op", "op-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}

	mgr := session.NewManager(&config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, q, session.NewEventBus())
	defer mgr.CloseAll()
	rec, err := mgr.Spawn(ctx, domain.SpawnRequest{Target: "local", Argv: []string{"/bin/bash"}})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}

	s := &Server{mgr: mgr, cfg: &config.Config{}, auth: authSvc, q: q}
	s.authzCadence = 50 * time.Millisecond // test-shortened; production uses the catalogued constant
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/session/{id}", s.requireAuth(s.wsSession))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	hdr := http.Header{}
	hdr.Set("Cookie", auth.CookieName+"="+token)
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/session/"+rec.ID,
		&websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatalf("operator dial: %v", err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"attach","last_seq":0}`)); err != nil {
		t.Fatalf("attach: %v", err)
	}

	// Phase 1 — operator input flows. Prove the write path is live before
	// the downgrade so the post-downgrade absence is evidence, not a broken
	// fixture.
	markerOK := filepath.Join(dir, "operator-wrote")
	if err := c.Write(ctx, websocket.MessageBinary, []byte("printf ok > "+markerOK+"\r")); err != nil {
		t.Fatalf("operator input write: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(markerOK); err == nil {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := os.Stat(markerOK); err != nil {
		t.Fatalf("fixture broken: operator input never reached shell: %v", err)
	}

	// Phase 2 — downgrade to viewer in the users table (the live join is
	// what re-resolution reads), then wait past the cadence and write again.
	if _, err := d.ExecContext(ctx, "UPDATE users SET role = 'viewer' WHERE username = 'op'"); err != nil {
		t.Fatalf("downgrade: %v", err)
	}
	time.Sleep(150 * time.Millisecond) // three cadence ticks
	markerBad := filepath.Join(dir, "downgraded-wrote")
	if err := c.Write(ctx, websocket.MessageBinary, []byte("printf bad > "+markerBad+"\r")); err != nil {
		t.Fatalf("post-downgrade input write: %v", err)
	}

	// The socket must answer the write-tier violation explicitly.
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	denied := false
	for !denied {
		_, data, err := c.Read(rctx)
		if err != nil {
			t.Fatalf("socket closed without explicit authorization error: %v", err)
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m["type"] == "error" && m["code"] == "action_restricted" {
			denied = true
		}
	}
	time.Sleep(400 * time.Millisecond)
	if _, err := os.Stat(markerBad); !os.IsNotExist(err) {
		t.Fatalf("downgraded operator input reached shell — re-resolution is not authorization truth: %v", err)
	}
}
