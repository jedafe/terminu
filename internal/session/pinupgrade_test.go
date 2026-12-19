//go:build linux

package session

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
)

// buildPinProbeFakeDevin compiles the target-correct pin fixture: one
// compiled executable whose live mode renders the real v3000 menu shape
// and idles, and whose --version mode blocks until the test releases it.
// A symlinked shell cannot test this path anymore — the security gate now
// measures /proc/<pid>/exe itself, which resolves through the symlink to
// the real shell binary. The fixture must therefore be the executable the
// kernel reports, exactly like the production truth it exercises.
func buildPinProbeFakeDevin(t *testing.T, releasePath string) string {
	t.Helper()
	tmp := t.TempDir()
	src := fmt.Sprintf(`package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		for {
			if _, err := os.Stat(%q); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Println("devin 3000.16.16")
		return
	}
	fmt.Print("How would you like to log in?\r\n\r\n ❭ 1 Log in with browser\r\n   2 Paste a token manually\r\n   3 Enterprise login\r\n\r\n ↑↓ select · ↵ confirm · esc cancel\r\n")
	for {
		time.Sleep(time.Hour)
	}
}
`, releasePath)
	srcPath := filepath.Join(tmp, "main.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatalf("write fake devin: %v", err)
	}
	exePath := filepath.Join(tmp, "devin")
	cmd := exec.Command("go", "build", "-o", exePath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake devin: %v — %s", err, out)
	}
	return exePath
}

// ADR-014 regression: a prompt scanned BEFORE the pin probe completes is
// emitted stripped, but eligibility is per-frame — when proof lands, the
// unchanged prompt must reach clients WITH its input bytes even though
// the session is idle (no output, no further gate events — a waiting
// menu is exactly quiescent). The pre-fix shape evaluated the strip once
// and deduped re-emission away, so first-shown prompts never became
// actuatable — the feature silently dead in exactly the flow operators
// first try.
func TestPinUpgradeEnrichesDisplayedPrompt(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()

	releasePath := filepath.Join(t.TempDir(), "release")
	devinSh := buildPinProbeFakeDevin(t, releasePath)

	m := NewManager(&config.Config{
		DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: "on",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, gen.New(d), NewEventBus())
	defer m.CloseAll()

	rec, err := m.Spawn(ctx, domain.SpawnRequest{
		Target: "local", Shell: devinSh, Name: "t", Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer func() { _ = m.Kill(ctx, rec.ID) }()
	sess, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	feed, unsub := sess.SubscribeState()
	defer unsub()

	inputsOf := func(u StateUpdate) []string {
		if u.Match == nil || u.Match.Prompt == nil {
			return nil
		}
		var out []string
		for _, o := range u.Match.Prompt.Options {
			out = append(out, o.Input)
		}
		return out
	}
	hasInput := func(ins []string) bool {
		for _, i := range ins {
			if i != "" {
				return true
			}
		}
		return false
	}

	// Phase 1: the stripped card — options present, inputs empty.
	deadline := time.After(8 * time.Second)
	strippedSeen := false
	for !strippedSeen {
		select {
		case u := <-feed:
			ins := inputsOf(u)
			if len(ins) >= 3 && !hasInput(ins) {
				strippedSeen = true
			} else if hasInput(ins) {
				t.Fatalf("inputs present before proof — strip broken: %v", ins)
			}
		case <-deadline:
			t.Fatal("no stripped prompt emission within 8s")
		}
	}

	// Drain residual gate events: the menu burst can carry more than one
	// scan trigger, and a scan landing after the release would propagate
	// through the key dimension — masking whether the pin-edge callback
	// (the only propagation path for a genuinely idle session) works.
	// Past this window the session is truly quiescent.
	time.Sleep(1500 * time.Millisecond)
	drainFeed(feed)

	// Proof lands — the probe goroutine completes. NOTHING else happens:
	// no output, no input, no scans. Propagation must arrive purely
	// through the pin-edge re-emission, because a waiting menu is idle.
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("release pin probe: %v", err)
	}

	deadline2 := time.After(8 * time.Second)
	for {
		select {
		case u := <-feed:
			ins := inputsOf(u)
			if hasInput(ins) {
				for _, i := range ins {
					if i != "" && i != "1\r" && i != "2\r" && i != "3\r" {
						t.Fatalf("unexpected input bytes %q", i)
					}
				}
				return // upgrade propagated — regression dead
			}
		case <-deadline2:
			t.Fatal("pin upgrade never enriched the idle displayed prompt — inputs stranded")
		}
	}
}

// drainFeed discards pending state emissions.
func drainFeed(ch <-chan StateUpdate) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// The probe machinery is per-tool, but completion must enrich EVERY
// session bound to that tool — two sessions waiting at identical menus
// during the probe window must render identical truth. The pre-fanout
// shape fired only the initiating scan's closure: the sibling, idle as
// waiting menus are, never re-evaluated — same prompt, same tool,
// different cards, in exactly the multi-session geometry operators live
// in.
func TestPinUpgradeFansOutToSiblingSessions(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()

	releasePath := filepath.Join(t.TempDir(), "release")
	devinSh := buildPinProbeFakeDevin(t, releasePath)

	m := NewManager(&config.Config{
		DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: "on",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, gen.New(d), NewEventBus())
	defer m.CloseAll()

	type sessFeed struct {
		id   string
		feed <-chan StateUpdate
		kill func()
	}
	var feeds []sessFeed
	for i := 0; i < 2; i++ {
		rec, err := m.Spawn(ctx, domain.SpawnRequest{
			Target: "local", Shell: devinSh, Name: "t", Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatalf("spawn %d: %v", i, err)
		}
		sess, err := m.Attach(rec.ID)
		if err != nil {
			t.Fatalf("attach %d: %v", i, err)
		}
		feed, unsub := sess.SubscribeState()
		defer unsub()
		feeds = append(feeds, sessFeed{id: rec.ID, feed: feed})
	}

	hasInput := func(u StateUpdate) bool {
		if u.Match == nil || u.Match.Prompt == nil {
			return false
		}
		for _, o := range u.Match.Prompt.Options {
			if o.Input != "" {
				return true
			}
		}
		return false
	}

	// Both sessions reach the stripped card.
	for i, f := range feeds {
		deadline := time.After(8 * time.Second)
		for seen := false; !seen; {
			select {
			case u := <-f.feed:
				if u.Match != nil && u.Match.Prompt != nil && len(u.Match.Prompt.Options) >= 3 {
					if hasInput(u) {
						t.Fatalf("session %d: inputs before proof — strip broken", i)
					}
					seen = true
				}
			case <-deadline:
				t.Fatalf("session %d: no stripped prompt emission", i)
			}
		}
	}

	// True idleness, then proof — no output, no scans, no writes.
	time.Sleep(1500 * time.Millisecond)
	for _, f := range feeds {
		drainFeed(f.feed)
	}
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("release pin probe: %v", err)
	}

	// BOTH sessions must enrich — the sibling is the regression.
	for i, f := range feeds {
		deadline := time.After(8 * time.Second)
		for enriched := false; !enriched; {
			select {
			case u := <-f.feed:
				if hasInput(u) {
					enriched = true
				}
			case <-deadline:
				t.Fatalf("session %d: pin edge never enriched the idle sibling", i)
			}
		}
	}
}
