//go:build linux

package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
)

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

	// devin-named bash: the binder keys on the foreground process name,
	// and basename-of-argv0 is what /proc truth reports.
	bin := t.TempDir()
	devinSh := filepath.Join(bin, "devin")
	if err := os.Symlink("/bin/bash", devinSh); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	m := NewManager(&config.Config{
		DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: "on",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, gen.New(d), NewEventBus())
	defer m.CloseAll()

	// The probe blocks on a test-controlled gate: scan 1 runs with the
	// probe in flight (status unknown), and proof lands only when the
	// test releases it — the real async completion timing.
	release := make(chan struct{})
	m.pins.mu.Lock()
	m.pins.execute = func(tool string) string {
		<-release
		return "3000.16.16"
	}
	m.pins.mu.Unlock()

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

	// The real v3000 menu grammar: interrogative title, bare-number rows
	// with the ❭ selection marker, keybinding footer — then read blocks,
	// quiescing the session exactly as a waiting CLI does.
	menu := "printf 'How would you like to log in?\\n\\n ❭ 1 Log in with browser\\n   2 Paste a token manually\\n   3 Enterprise login\\n\\n ↑↓ select · ↵ confirm · esc cancel\\n'; read x\n"
	if err := sess.Write([]byte(menu)); err != nil {
		t.Fatalf("write: %v", err)
	}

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
	close(release)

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

	bin := t.TempDir()
	devinSh := filepath.Join(bin, "devin")
	if err := os.Symlink("/bin/bash", devinSh); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	m := NewManager(&config.Config{
		DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: "on",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, gen.New(d), NewEventBus())
	defer m.CloseAll()

	release := make(chan struct{})
	m.pins.mu.Lock()
	m.pins.execute = func(tool string) string {
		<-release
		return "3000.16.16"
	}
	m.pins.mu.Unlock()

	menu := "printf 'How would you like to log in?\\n\\n ❭ 1 Log in with browser\\n   2 Paste a token manually\\n   3 Enterprise login\\n\\n ↑↓ select · ↵ confirm · esc cancel\\n'; read x\n"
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
		if err := sess.Write([]byte(menu)); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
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
	close(release)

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
