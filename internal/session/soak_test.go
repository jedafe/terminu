// Ref: roadmap Phase 08 task 8.09 — the live soak. Fixture replay proves
// Detect() against transcripts; this harness measures the LIVE pipeline —
// real PTY, real shell, real quiescence gate — against informational-list
// traffic in the shapes of the incident that removed actuation. The
// measurement is the enablement evidence: numbered or bulleted output
// alone never produces an option/waiting match, while a genuine prompt in
// the same session still must — precision and recall in one pass.
package session

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
)

// TestLiveSoakNegativeTraffic drives the informational-list shapes through
// the full detection pipeline and measures what surfaces. The contract:
// no shape may ever produce a kind-carrying wait or a prompt card; a
// low-confidence unknown at a genuinely idle shell is the honest truth and
// explicitly tolerated. The positive control closes the measurement — a
// real y/n prompt in the same traffic stream must still detect.
func TestLiveSoakNegativeTraffic(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	bus := NewEventBus()
	m := NewManager(&config.Config{
		DataDir:          t.TempDir(),
		LocalTargetMode:  "container",
		SessionBufferKB:  64,
		QuiescenceMS:     80,
		ScanBottomRows:   12,
		ScreenScrollback: 0,
		MaxSessions:      8,
	}, gen.New(d), bus)
	defer m.CloseAll()
	sub := bus.Sub()
	defer bus.Unsub(sub)

	// The negative corpus as live shell traffic — the shapes end at the
	// list where geometry offers no incidental protection, exactly as a
	// report or todo display does. Every scenario first scrolls filler so
	// the shape lands inside the bottom scan band as real scrolled output
	// does — traffic that never enters the band measures nothing — and
	// the list ending the output puts the cursor inside G2's proximity
	// window: no incidental geometric protection, only evidence discipline.
	fill := "for i in $(seq 1 14); do echo filler$i; done; "
	scenarios := map[string]string{
		"numbered-report":  fill + "printf 'here is what changed in this release:\\n\\n1. input forwarding is now exact\\n2. ring reads honor budgets\\n3. fanout ordering is structural\\n'\n",
		"todo-checkmarks":  fill + "printf '  1. \xe2\x9c\x93 parse the schema\\n  2. \xe2\x96\xb6 implement the path\\n  3. write the tests\\n'\n",
		"lettered-summary": fill + "printf 'summary of changes:\\n\\na. first change\\nb. second change\\nc. third change\\n'\n",
		"help-enum":        fill + "printf 'usage: tool <command>\\n\\ncommands:\\n  1. new    create\\n  2. list   show\\n  3. attach join\\n'\n",
		"progress-bullets": fill + "printf 'progress so far:\\n\\n- fixed the ring\\n- verified the model\\n- checking fanout\\n'\n",
	}

	type outcome struct {
		name string
		id   string
	}
	var sessions []outcome
	for name, script := range scenarios {
		rec, err := m.Spawn(ctx, domain.SpawnRequest{
			Target: "local", Shell: "/bin/bash", Name: name, Cols: 80, Rows: 24,
		})
		if err != nil {
			t.Fatalf("spawn %s: %v", name, err)
		}
		s, err := m.Attach(rec.ID)
		if err != nil {
			t.Fatalf("attach %s: %v", name, err)
		}
		if err := s.Write([]byte(script)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		sessions = append(sessions, outcome{name, rec.ID})
	}

	// Measure every detection transition over a multi-cycle window — a
	// single quiescence pass proving nothing is not evidence; sustained
	// silence across repeated scans is.
	violations := map[string][]string{}
	deadline := time.Now().Add(2500 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case e := <-sub:
			if e.Type != "agent.state" || e.State != string(domain.StateWaitingForInput) {
				continue
			}
			// G4's low unknown at an idle shell is truth, not noise. An
			// EMPTY kind on a waiting state is never legitimate — no
			// adapter emits it — so it counts as a violation rather than
			// hiding behind tolerance.
			if e.Kind == string(domain.WaitUnknown) {
				continue
			}
			name := e.SessionID
			for _, o := range sessions {
				if o.id == e.SessionID {
					name = o.name
				}
			}
			violations[name] = append(violations[name], fmt.Sprintf("%s/%s@%s", e.Kind, e.Confidence, e.State))
		case <-time.After(200 * time.Millisecond):
		}
	}
	if len(violations) != 0 {
		t.Fatalf("informational traffic produced waiting matches: %v", violations)
	}

	// Positive control in one of the same sessions — the pipeline must
	// not merely be dead: a genuine trailing y/n still detects.
	s, err := m.Attach(sessions[0].id)
	if err != nil {
		t.Fatalf("reattach: %v", err)
	}
	if err := s.Write([]byte("printf 'proceed? [y/N] '; read x\n")); err != nil {
		t.Fatalf("control write: %v", err)
	}
	controlDeadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-sub:
			if e.Type == "agent.state" && e.SessionID == sessions[0].id &&
				e.State == string(domain.StateWaitingForInput) && e.Kind == string(domain.WaitConfirm) {
				return // precision measured, recall proven — soak green
			}
		case <-controlDeadline:
			t.Fatal("positive control: genuine y/n prompt never detected — pipeline is dead, not precise")
		}
	}
}
