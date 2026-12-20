//go:build linux

package server

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/session"
)

// The dead-replay resync contract (§03): a client that saw part of the
// output live reconnects after death with last_seq > 0. Replay must
// carry the ORIGINAL ring seqs filtered by last_seq — renumbered frames
// would either duplicate (already-seen bytes replayed) or drop (frames
// numbered below the client's cursor) content. This is the regression
// test for the renumbering bug: before the fix, replay minted seqs
// starting at 1, so a reconnecting client's dedup cursor silently
// swallowed real output.
func TestWsDeadReplayResync(t *testing.T) {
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

	// Interleaved sleeps force multiple distinct ring chunks — a
	// single-frame replay can't exercise seq filtering.
	rec, err := mgr.Spawn(ctx, domain.SpawnRequest{
		Target: "local", Shell: "/bin/sh",
		Argv: []string{"sh", "-c",
			"printf 'AAA'; sleep 0.15; printf 'BBB'; sleep 0.15; printf 'CCC'; sleep 0.1"},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := mgr.Attach(rec.ID); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still live")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Whitebox: read the replay plan — original chunk seqs + bytes.
	frames, ok, err := mgr.DeadReplay(rec.ID)
	if err != nil || !ok {
		t.Fatalf("dead replay plan: ok=%v err=%v", ok, err)
	}
	if len(frames) < 2 {
		t.Fatalf("need ≥2 chunks to test filtering, got %d", len(frames))
	}
	// Pick a mid-stream cursor: everything before frames[k] was "seen".
	k := len(frames) / 2
	lastSeq := frames[k-1].Seq

	mux := http.NewServeMux()
	mux.HandleFunc("/ws/session/{id}", withTestPrincipal("operator", s.wsSession))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/session/"+rec.ID, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
	attach, _ := json.Marshal(map[string]any{"type": "attach", "last_seq": lastSeq})
	if err := c.Write(ctx, websocket.MessageText, attach); err != nil {
		t.Fatalf("attach: %v", err)
	}

	var got []byte
	eof := false
	for i := 0; i < 200 && !eof; i++ {
		mt, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if mt == websocket.MessageBinary {
			seq := binary.BigEndian.Uint64(data[:8])
			if seq <= lastSeq {
				t.Fatalf("frame seq %d ≤ cursor %d — replayed already-seen bytes", seq, lastSeq)
			}
			got = append(got, data[8:]...)
			continue
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["type"] == "eof" {
			eof = true
		}
	}
	if !eof {
		t.Fatal("no eof")
	}

	// The replayed bytes must be exactly the chunks the client had not
	// seen — no duplication, no loss.
	var want []byte
	for _, f := range frames {
		if f.Seq > lastSeq {
			want = append(want, f.Data...)
		}
	}
	if string(got) != string(want) {
		t.Fatalf("content mismatch:\n got %q\nwant %q", got, want)
	}
	if len(want) == 0 {
		t.Fatal("test cursor swallowed everything — bad fixture")
	}
}
