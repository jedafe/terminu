// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2 — the composer
// evidence chain's integration proof: a real PTY running a process that
// presents exactly the devin composer's measured shape (raw-mode,
// echo-off, non-shell foreground, the bare '>' input row with cursor),
// classified through the same evidence path the server uses. The chain
// is bound-adapter + verified pin + foreground match + invocation-time
// re-detection — every link real here except the binary itself, which
// is the honest boundary of what a fixture can prove.
package session

import (
	"context"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/inserttext"
)

// fakeComposer is the measured devin composer shape: raw mode, echo
// suppressed, output then the bare '>' input row with the cursor parked
// on it — exactly what the devin adapter's freetext detection matches.
const fakeComposerProg = `import sys,tty,time,os
tty.setraw(0)
os.write(1,b"working setup line\r\n\r\n> ")
time.sleep(30)
`

// seedVerifiedPin pins the tool's status without letting the async probe
// machinery overwrite it — the retry-window reservation is the in-package
// honest stand-in for a completed target-correct probe.
func seedVerifiedPin(t *testing.T, m *Manager, tool string) {
	t.Helper()
	m.pins.mu.Lock()
	m.pins.status[tool] = adapter.PinVerified
	m.pins.probeFailedAt[tool] = time.Now()
	m.pins.mu.Unlock()
}

func TestInputContextComposerEvidence(t *testing.T) {
	m := inputctxManager(t)
	seedVerifiedPin(t, m, "devin")

	// spawn a process whose argv0 is "devin" (exec -a) presenting the
	// composer shape — the adapter binds by foreground identity exactly
	// as it does for the real binary.
	rec, err := m.Spawn(context.Background(), domain.SpawnRequest{
		Target: "local", Name: "composer", Shell: "/bin/bash",
		Argv: []string{"bash", "-c", "exec -a devin python3 -c '" + fakeComposerProg + "'"},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	t.Cleanup(func() { _ = m.Kill(context.Background(), rec.ID) })
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	// the chain assembles through the real pipeline: gate fires, the
	// foreground matches the devin adapter, the binding lands — then
	// invocation-time re-detection identifies the composer and the
	// evidence preempts the generic raw-mode non-shell denial
	awaitClass(t, s, inserttext.ClassAgentComposer, "")
}

func TestInputContextComposerRequiresVerifiedPin(t *testing.T) {
	m := inputctxManager(t)
	// no pin seeding — status unknown. Identical composer shape, and
	// the chain must refuse: unverified patterns are not evidence.
	rec, err := m.Spawn(context.Background(), domain.SpawnRequest{
		Target: "local", Name: "composer", Shell: "/bin/bash",
		Argv: []string{"bash", "-c", "exec -a devin python3 -c '" + fakeComposerProg + "'"},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	t.Cleanup(func() { _ = m.Kill(context.Background(), rec.ID) })
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	// give the pipeline time to bind + detect, then prove the class
	// never positive-classifies — the denial is the raw non-shell one
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cls, _ := s.InputContext(context.Background()); cls == inserttext.ClassAgentComposer {
			t.Fatal("composer positive-classified without a verified pin")
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, deny := s.InputContext(context.Background())
	if deny != inserttext.DenyForegroundNotShell {
		t.Fatalf("got denial %q, want foreground_not_shell", deny)
	}
}
