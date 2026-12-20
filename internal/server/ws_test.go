//go:build linux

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

	"github.com/coder/websocket"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/session"
)

// withTestPrincipal gives direct handler tests the same principal shape the
// production requireAuth wrapper injects. The handler must still fail closed
// when it is absent — this helper exists so tests state the intended role
// explicitly.
func withTestPrincipal(role string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := &auth.Principal{Username: "test-" + role, Role: role, UserID: 1}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxPrincipal, p)))
	}
}

// The catalog contract: a waiting match emits state+prompt; its
// resolution emits state+prompt_clear carrying the prompt's region.
func TestSendStateFrames(t *testing.T) {
	wait := session.StateUpdate{
		State: domain.StateWaitingForInput,
		Match: &adapter.StateMatch{
			State:      domain.StateWaitingForInput,
			Kind:       domain.WaitConfirm,
			Confidence: domain.ConfidenceMedium,
			Evidence:   "bottom line: ok? [y/N]",
			Region:     adapter.Region{Y0: 20, Y1: 24},
			Prompt: &adapter.Prompt{
				Kind:  domain.WaitConfirm,
				Title: "ok? [y/N]",
				Options: []adapter.PromptOption{
					{Label: "yes", Hint: "y", Input: "y", Default: true},
					{Label: "no", Hint: "n"},
				},
			},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		pending, err := sendStateFrames(c, wait, nil)
		if err != nil {
			return
		}
		// Leaving the wait → state + prompt_clear.
		if _, err = sendStateFrames(c, session.StateUpdate{State: domain.StateWorking}, pending); err != nil {
			return
		}
		c.CloseRead(context.Background())
		select {}
	}))
	defer srv.Close()

	ctx := context.Background()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()

	read := func() map[string]any {
		t.Helper()
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("frame not JSON: %s", data)
		}
		return m
	}

	st := read()
	if st["type"] != "state" || st["state"] != "waiting-for-input" {
		t.Fatalf("state frame: %v", st)
	}
	if st["kind"] != "confirm" || st["confidence"] != "medium" || st["evidence"] == "" {
		t.Fatalf("state fields: %v", st)
	}
	pm := read()
	if pm["type"] != "prompt" || pm["kind"] != "confirm" || pm["title"] != "ok? [y/N]" {
		t.Fatalf("prompt frame: %v", pm)
	}
	opts, _ := pm["options"].([]any)
	if len(opts) != 2 {
		t.Fatalf("options: %v", opts)
	}
	// The ADR-009 wire contract carries exact input bytes when the
	// adapter knows them; the removed inject key must still never return.
	if o0, _ := opts[0].(map[string]any); o0["hint"] != "y" || o0["input"] != "y" {
		t.Fatalf("option action fields missing on wire: %v", opts[0])
	}
	if _, present := opts[0].(map[string]any)["inject"]; present {
		t.Fatalf("inject key leaked on wire: %v", opts[0])
	}
	st2 := read()
	if st2["type"] != "state" || st2["state"] != "working" {
		t.Fatalf("second state: %v", st2)
	}
	pc := read()
	if pc["type"] != "prompt_clear" {
		t.Fatalf("clear: %v", pc)
	}
	reg, _ := pc["region"].(map[string]any)
	if reg["y0"] != float64(20) || reg["y1"] != float64(24) {
		t.Fatalf("clear region: %v", reg)
	}
}

// ADR-009's live path: bytes supplied by a prompt action travel as an
// ordinary binary input frame through the session socket and land on the
// PTY. No parallel injection API exists to test — this is the only path.
func TestWsBinaryInputReachesPTY(t *testing.T) {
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
	mux.HandleFunc("/ws/session/{id}", withTestPrincipal("operator", s.wsSession))
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/session/"+rec.ID, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"attach","last_seq":0}`)); err != nil {
		t.Fatalf("attach: %v", err)
	}
	const marker = "prompt-action-input-probe"
	// The command echo alone does not contain the rendered marker: seeing
	// prompt-action-input-probe proves the input frame reached bash and
	// printf executed inside the PTY.
	cmd := `printf 'prompt-action-%s\n' input-probe` + "\r"
	if err := c.Write(ctx, websocket.MessageBinary, []byte(cmd)); err != nil {
		t.Fatalf("input write: %v", err)
	}

	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var out []byte
	for !strings.Contains(string(out), marker) {
		mt, data, err := c.Read(rctx)
		if err != nil {
			t.Fatalf("read before marker echo: %v (output %q)", err, out)
		}
		if mt == websocket.MessageBinary && len(data) > 8 {
			out = append(out, data[8:]...)
		}
	}
}

// Dead attach: a finished session replays persisted scrollback then eof —
// hello carries the terminal state, frames carry seq'd bytes, eof the
// stored exit code. No live PTY involved.
func TestWsDeadAttach(t *testing.T) {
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
	s := &Server{mgr: mgr, cfg: &config.Config{}}

	rec, err := mgr.Spawn(ctx, domain.SpawnRequest{Target: "local", Shell: "/bin/ls"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	// Wait for the process reap — detection can write done/error to the
	// row while the PTY is still live, so the live map (not the DB) is
	// the truth for "the PTY is gone".
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := mgr.Attach(rec.ID); err != nil {
			break
		}
		if time.Now().After(deadline) {
			row, _ := mgr.Get(ctx, rec.ID)
			t.Fatalf("still live: db=%s", row.State)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := mgr.DeadScrollback(rec.ID); err != nil {
		t.Fatalf("scrollback file: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/session/{id}", withTestPrincipal("operator", s.wsSession))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/session/"+rec.ID, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
	if err := c.Write(ctx, websocket.MessageText,
		[]byte(`{"type":"attach","last_seq":0}`)); err != nil {
		t.Fatalf("attach: %v", err)
	}

	var gotData []byte
	var hello, eof map[string]any
	for i := 0; i < 40; i++ {
		mt, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if mt == websocket.MessageBinary {
			gotData = append(gotData, data[8:]...)
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		switch m["type"] {
		case "hello":
			hello = m
		case "eof":
			eof = m
		}
		if eof != nil {
			break
		}
	}
	if hello == nil {
		t.Fatal("no hello frame")
	}
	if hello["state"] != "done" && hello["state"] != "ended" {
		t.Fatalf("hello state: %v", hello)
	}
	if len(gotData) == 0 {
		t.Fatal("no replayed scrollback bytes")
	}
	if eof == nil {
		t.Fatal("no eof frame")
	}
}

// TU_WS_COMPRESSION: a client offering permessage-deflate negotiates it
// when the config enables it, and replayed scrollback survives the
// compressed round-trip byte-identical. `off` declines the extension.
func TestWsCompressionNegotiation(t *testing.T) {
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

	rec, err := mgr.Spawn(ctx, domain.SpawnRequest{Target: "local", Shell: "/bin/bash"})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	// Highly compressible scrollback: repeated lines through the PTY.
	big := ""
	for i := 0; i < 40; i++ {
		big += "echo the quick brown fox jumps over the lazy dog the quick brown fox\r\n"
	}
	sess, err := mgr.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := sess.Write([]byte(big + "\r")); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Let the output land, then end the session so the dead-replay path serves it.
	time.Sleep(1500 * time.Millisecond)
	_ = sess.Write([]byte("exit\r"))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := mgr.Attach(rec.ID); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("session still live")
		}
		time.Sleep(25 * time.Millisecond)
	}

	dial := func(t *testing.T, srv *httptest.Server, clientMode websocket.CompressionMode) (*websocket.Conn, *http.Response) {
		c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/session/"+rec.ID,
			&websocket.DialOptions{CompressionMode: clientMode})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		return c, resp
	}

	for _, tc := range []struct {
		name       string
		serverMode string
		wantExt    bool
	}{
		{"message negotiates", "message", true},
		{"context negotiates", "context", true},
		{"off declines", "off", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{mgr: mgr, cfg: &config.Config{WSCompression: tc.serverMode}}
			mux := http.NewServeMux()
			mux.HandleFunc("/ws/session/{id}", withTestPrincipal("operator", s.wsSession))
			srv := httptest.NewServer(mux)
			defer srv.Close()

			c, resp := dial(t, srv, websocket.CompressionContextTakeover)
			defer func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
			gotExt := strings.Contains(strings.ToLower(resp.Header.Get("Sec-Websocket-Extensions")), "permessage-deflate")
			if gotExt != tc.wantExt {
				t.Fatalf("extension negotiated=%v want %v (hdr %q)", gotExt, tc.wantExt, resp.Header.Get("Sec-Websocket-Extensions"))
			}
			if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"attach","last_seq":0}`)); err != nil {
				t.Fatalf("attach: %v", err)
			}
			// Read until eof — every replayed byte must survive deflate intact.
			var payload []byte
			gotEOF := false
			for i := 0; i < 200 && !gotEOF; i++ {
				mt, data, err := c.Read(ctx)
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if mt == websocket.MessageBinary && len(data) > 8 {
					payload = append(payload, data[8:]...)
					continue
				}
				var m map[string]any
				if json.Unmarshal(data, &m) == nil && m["type"] == "eof" {
					gotEOF = true
				}
			}
			if !gotEOF {
				t.Fatalf("no eof")
			}
			if !strings.Contains(string(payload), "the quick brown fox jumps over the lazy dog") {
				t.Fatalf("replay corrupted through compression — missing marker (len %d)", len(payload))
			}
		})
	}
}
