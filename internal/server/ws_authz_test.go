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
