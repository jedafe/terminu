//go:build linux

// Ref: .teos/adr/ADR-014-prompt-action-opt-in.md — target-correct SSH
// prompt-pin proof. The fixture path is deliberately absent from central's
// PATH, so enrichment cannot come from the informational PATH badge store:
// only brokered endpoint evidence executing /proc/<pid>/exe can prove it.
package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSSHPromptPinUsesEndpointProcessEvidence(t *testing.T) {
	rig := newSSHIctxRig(t)
	releasePath := filepath.Join(t.TempDir(), "release")
	exe := buildPinProbeFakeDevin(t, releasePath)

	s := rig.spawn(t)
	feed, unsub := s.SubscribeState()
	defer unsub()

	time.Sleep(500 * time.Millisecond)
	if err := s.Write([]byte(shellQuote(exe) + "\n")); err != nil {
		t.Fatalf("run fixture: %v", err)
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
	hasOptions := func(u StateUpdate) bool {
		return u.Match != nil && u.Match.Prompt != nil && len(u.Match.Prompt.Options) >= 3
	}

	// The prompt appears before proof: because the executable exists only
	// at the endpoint path and central's PATH cannot resolve it, a stripped
	// card here already rules out the old PATH-global actuation authority.
	deadline := time.After(10 * time.Second)
	for stripped := false; !stripped; {
		select {
		case u := <-feed:
			if hasOptions(u) {
				if hasInput(u) {
					t.Fatal("input bytes present before endpoint proof — PATH-global pin leaked into actuation")
				}
				stripped = true
			}
		case <-deadline:
			t.Fatal("no stripped endpoint prompt card")
		}
	}

	time.Sleep(1500 * time.Millisecond)
	drainFeed(feed)
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("release endpoint probe: %v", err)
	}

	deadline = time.After(12 * time.Second)
	for enriched := false; !enriched; {
		select {
		case u := <-feed:
			if hasInput(u) {
				enriched = true
			}
		case <-deadline:
			fg, fgErr := s.Foreground()
			rig.m.targetPins.mu.Lock()
			states := make(map[string]sshTargetPinProcess)
			for k, e := range rig.m.targetPins.ssh {
				states[k] = *e
			}
			rig.m.targetPins.mu.Unlock()
			t.Fatalf("endpoint pin proof never enriched the idle SSH prompt — fg=%+v err=%v pins=%+v", fg, fgErr, states)
		}
	}
}

// SSH pin evidence is process-foreground evidence, not a permanent badge.
// When the measured process leaves the foreground, its cache entry must be
// dropped even if the executable inode remains perfectly probeable; otherwise
// daemon memory — and later evidence reasoning — accumulates every agent ever
// run on the endpoint.
func TestSSHPromptPinDropsWhenForegroundLeaves(t *testing.T) {
	rig := newSSHIctxRig(t)
	releasePath := filepath.Join(t.TempDir(), "release")
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatalf("release endpoint probe: %v", err)
	}
	exe := buildPinProbeFakeDevin(t, releasePath)

	s := rig.spawn(t)
	feed, unsub := s.SubscribeState()
	defer unsub()

	time.Sleep(500 * time.Millisecond)
	if err := s.Write([]byte(shellQuote(exe) + "\n")); err != nil {
		t.Fatalf("run fixture: %v", err)
	}

	deadline := time.After(12 * time.Second)
	for enriched := false; !enriched; {
		select {
		case u := <-feed:
			if u.Match != nil && u.Match.Prompt != nil {
				for _, o := range u.Match.Prompt.Options {
					if o.Input != "" {
						enriched = true
						break
					}
				}
			}
		case <-deadline:
			t.Fatal("endpoint pin proof never enriched the SSH prompt")
		}
	}

	rig.m.targetPins.mu.Lock()
	entries := len(rig.m.targetPins.ssh)
	rig.m.targetPins.mu.Unlock()
	if entries == 0 {
		t.Fatal("enriched prompt had no SSH target-pin cache entry")
	}

	if err := s.Write([]byte{0x03}); err != nil { // SIGINT the foreground fixture
		t.Fatalf("interrupt fixture: %v", err)
	}
	waitDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(waitDeadline) {
		rig.m.targetPins.mu.Lock()
		entries = len(rig.m.targetPins.ssh)
		rig.m.targetPins.mu.Unlock()
		if entries == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("SSH target-pin entries survived foreground exit: %d", entries)
}
