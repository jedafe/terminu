package session

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/gate"
	"github.com/jedafe/terminu/internal/proc"
)

// withEnvPairs: env must merge into an existing env-wrapper (zsh managed
// env) rather than nest, and never reorder the command itself.
func TestWithEnvPairs(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		env  []string
		want []string
	}{
		{"no pairs passthrough", []string{"zsh", "-l"}, nil, []string{"zsh", "-l"}},
		{"direct command wraps", []string{"claude", "--continue"}, []string{"FOO=1"},
			[]string{"env", "FOO=1", "claude", "--continue"}},
		{"merges existing env prefix", []string{"env", "ZDOTDIR=/x", "zsh", "-l"}, []string{"FOO=1"},
			[]string{"env", "ZDOTDIR=/x", "FOO=1", "zsh", "-l"}},
		{"empty argv safe", nil, []string{"FOO=1"}, nil},
	} {
		if got := withEnvPairs(tc.argv, tc.env); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

// argvJSON/argvParse round-trip: exact structured argv on the row —
// spaces inside elements must survive (no lossy join).
func TestArgvRoundTrip(t *testing.T) {
	in := []string{"env", "MSG=hello world", "zsh", "-l"}
	if got := argvParse(argvJSON(in)); !reflect.DeepEqual(got, in) {
		t.Fatalf("round trip: got %v want %v", got, in)
	}
	if got := argvParse("[]"); got != nil {
		t.Fatalf("empty: got %v", got)
	}
	if got := argvParse("not json"); got != nil {
		t.Fatalf("corrupt: got %v", got)
	}
}

func TestHostChdirArgvUsesConstantProgramAndPositionalArgs(t *testing.T) {
	got := hostChdirArgv("/home/op dir", []string{"env", "MSG=hello world", "zsh", "-l"})
	want := []string{"/bin/sh", "-c", `cd "$1" || exit 126; shift; exec "$@"`, "terminu-host-exec", "/home/op dir", "env", "MSG=hello world", "zsh", "-l"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

// §03/§05 spawn honesty: a launch-profile spawn records the exact argv,
// tool binding, and effective cwd on the row, and the profile's adapter
// survives a non-agent foreground process (the wrapper shell or a helper)
// instead of being unbound before the agent's first byte.
func TestSpawnRecordsLaunchMetadataAndPrebinds(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	q := gen.New(d)
	m := NewManager(&config.Config{
		DataDir:          t.TempDir(),
		LocalTargetMode:  "container",
		SessionBufferKB:  64,
		QuiescenceMS:     80,
		ScanBottomRows:   12,
		ScreenScrollback: 0,
		MaxSessions:      5,
	}, q, NewEventBus())

	argv := []string{"sleep", "30"}
	rec, err := m.Spawn(ctx, domain.SpawnRequest{
		Target: "local", Name: "claude-profile", Argv: argv, Tool: "claude",
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer func() { _ = m.Kill(ctx, rec.ID) }()

	if rec.Tool != "claude" {
		t.Fatalf("returned tool = %q want claude", rec.Tool)
	}
	if !reflect.DeepEqual(rec.Argv, argv) {
		t.Fatalf("returned argv = %v want %v", rec.Argv, argv)
	}
	row, err := q.GetSession(ctx, rec.ID)
	if err != nil {
		t.Fatalf("get row: %v", err)
	}
	if row.Tool != "claude" {
		t.Fatalf("stored tool = %q want claude", row.Tool)
	}
	if got := argvParse(row.Argv); !reflect.DeepEqual(got, argv) {
		t.Fatalf("stored argv = %v want %v", got, argv)
	}
	if home, _ := os.UserHomeDir(); home != "" && row.Cwd != home {
		t.Fatalf("stored cwd = %q want effective cwd %q", row.Cwd, home)
	}
	if tool, adapted := m.reg.Bound(rec.ID); !adapted || tool != "claude" {
		t.Fatalf("initial binding = %q/%v want claude/true", tool, adapted)
	}

	// A helper/shell foreground that matches no curated adapter must not
	// unbind the profile's adapter — process matches may replace it, but
	// an unmatched process is not evidence that the session stopped being
	// the launched agent.
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	m.reg.handle(s, gate.Event{
		Reason: gate.ReasonOnDemand,
		FG:     proc.Info{PID: 424242, PGID: 424242, Comm: "sleep", Argv: argv},
	}, &adapter.SessionCtx{SessionID: rec.ID, ScanBottomRows: 12})
	if tool, adapted := m.reg.Bound(rec.ID); !adapted || tool != "claude" {
		t.Fatalf("post-helper binding = %q/%v want claude/true", tool, adapted)
	}
}

// Adapter routing keys on argv as well as the process name. If the first
// gate snapshot catches a process before cmdline has materialized (or an
// exec replaces the image without changing pid), a later same-pid snapshot
// with richer argv must rebind — otherwise node-launched agents can stay
// unbound for the whole session.
func TestRegistryRebindsWhenProcessImageMaterializes(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	m := NewManager(&config.Config{
		DataDir:          t.TempDir(),
		LocalTargetMode:  "container",
		SessionBufferKB:  64,
		QuiescenceMS:     80,
		ScanBottomRows:   12,
		ScreenScrollback: 0,
		MaxSessions:      5,
	}, gen.New(d), NewEventBus())

	rec, err := m.Spawn(ctx, domain.SpawnRequest{
		Target: "local", Name: "image-race", Shell: "/bin/bash",
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer func() { _ = m.Kill(ctx, rec.ID) }()
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	fg := proc.Info{PID: 434343, PGID: 434343, Comm: "node"}
	actx := &adapter.SessionCtx{SessionID: rec.ID, ScanBottomRows: 12}
	m.reg.handle(s, gate.Event{Reason: gate.ReasonOnDemand, FG: fg}, actx)
	if tool, adapted := m.reg.Bound(rec.ID); adapted || tool != "" {
		t.Fatalf("empty argv binding = %q/%v want unbound", tool, adapted)
	}

	fg.Argv = []string{"node", "/usr/local/lib/node_modules/@anthropic-ai/claude/cli.js"}
	m.reg.handle(s, gate.Event{Reason: gate.ReasonOnDemand, FG: fg}, actx)
	if tool, adapted := m.reg.Bound(rec.ID); !adapted || tool != "claude" {
		t.Fatalf("materialized argv binding = %q/%v want claude/true", tool, adapted)
	}
}

// Planning exposes the literal placement wrapper before execution: host-mode
// sudo and the constant cwd trampoline are part of the audited child argv.
func TestSpawnPlanAuditArgvIncludesHostPlacement(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	m := NewManager(&config.Config{
		DataDir: t.TempDir(), LocalTargetMode: "host", HostUser: "operator",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 5,
	}, gen.New(d), NewEventBus())
	plan, err := m.PlanSpawn(domain.SpawnRequest{Target: "local", Shell: "/bin/sh", Cwd: "/work dir"})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	want := append([]string{"sudo", "-n", "-Hu", "operator", "--"},
		hostChdirArgv("/work dir", []string{"/bin/sh", "-l"})...)
	if got := plan.AuditArgv(); !reflect.DeepEqual(got, want) {
		t.Fatalf("audit argv = %#v want %#v", got, want)
	}
}

// The launch-profile fallback is only a startup bridge. Once the curated
// agent process has actually been observed, a later plain-shell foreground
// must unbind it — otherwise prompts from the shell can be misread through
// the exited agent's adapter.
func TestPreboundAdapterDoesNotStickAfterCuratedProcessExits(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	m := NewManager(&config.Config{
		DataDir:          t.TempDir(),
		LocalTargetMode:  "container",
		SessionBufferKB:  64,
		QuiescenceMS:     80,
		ScanBottomRows:   12,
		ScreenScrollback: 0,
		MaxSessions:      5,
	}, gen.New(d), NewEventBus())
	rec, err := m.Spawn(ctx, domain.SpawnRequest{
		Target: "local", Argv: []string{"sleep", "30"}, Tool: "claude",
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	defer func() { _ = m.Kill(ctx, rec.ID) }()
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	actx := &adapter.SessionCtx{SessionID: rec.ID, ScanBottomRows: 12}

	m.reg.handle(s, gate.Event{Reason: gate.ReasonOnDemand,
		FG: proc.Info{PID: 454545, PGID: 454545, Comm: "sh", Argv: []string{"sh"}}}, actx)
	if tool, adapted := m.reg.Bound(rec.ID); !adapted || tool != "claude" {
		t.Fatalf("pre-match wrapper binding = %q/%v want claude/true", tool, adapted)
	}
	m.reg.handle(s, gate.Event{Reason: gate.ReasonOnDemand,
		FG: proc.Info{PID: 454546, PGID: 454546, Comm: "claude", Argv: []string{"claude"}}}, actx)
	m.reg.handle(s, gate.Event{Reason: gate.ReasonOnDemand,
		FG: proc.Info{PID: 454547, PGID: 454547, Comm: "sh", Argv: []string{"sh"}}}, actx)
	if tool, adapted := m.reg.Bound(rec.ID); adapted || tool != "" {
		t.Fatalf("post-exit shell binding = %q/%v want unbound", tool, adapted)
	}
}

func TestStripPromptInputsRemovesOnlyMachineBytes(t *testing.T) {
	in := &adapter.StateMatch{
		State: domain.StateWaitingForInput,
		Prompt: &adapter.Prompt{Options: []adapter.PromptOption{
			{Label: "Yes", Hint: "y", Input: "y"},
			{Label: "No", Hint: "n", Input: "n"},
		}},
	}
	out := stripPromptInputs(in)
	if out == in || out.Prompt == in.Prompt {
		t.Fatal("strip must copy, not mutate the adapter result")
	}
	if out.Prompt.Options[0].Input != "" || out.Prompt.Options[1].Input != "" {
		t.Fatalf("inputs survived strip: %+v", out.Prompt.Options)
	}
	if out.Prompt.Options[0].Hint != "y" || in.Prompt.Options[0].Input != "y" {
		t.Fatalf("strip mutated hints or source: %+v / %+v", out, in)
	}
}

type inputPinOverrideAdapter struct {
	adapter.Adapter
	pin adapter.AdapterPin
}

func (a inputPinOverrideAdapter) Pin() adapter.AdapterPin { return a.pin }

// TestActuationEligibilityPolicy pins the complete ADR-014 gate: every
// condition necessary, no subset sufficient. The strip path is the default
// shape — machine bytes exist only when the whole conjunction holds.
func TestActuationEligibilityPolicy(t *testing.T) {
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	defer func() { _ = d.Close() }()
	mgrCfg := &config.Config{DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: "on"}
	m := NewManager(mgrCfg, gen.New(d), NewEventBus())

	eligibleMatch := &adapter.StateMatch{
		State:      domain.StateWaitingForInput,
		Confidence: domain.ConfidenceHigh,
		Prompt: &adapter.Prompt{
			Kind:    domain.WaitOption,
			Title:   "pick",
			Options: []adapter.PromptOption{{Label: "1. yes", Input: "1\r"}},
		},
	}
	m.pins.mu.Lock()
	m.pins.status["devin"] = adapter.PinVerified
	m.pins.mu.Unlock()

	if !m.reg.actuationAllowed(adapter.Devin(), eligibleMatch, adapter.PinVerified) {
		t.Fatal("devin: high-confidence input-verified pinned option match must be eligible when opted in")
	}

	// Operator opt-in is the master gate — everything else perfect is not enough.
	off := NewManager(&config.Config{DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: "off"}, gen.New(d), NewEventBus())
	off.pins.mu.Lock()
	off.pins.status["devin"] = adapter.PinVerified
	off.pins.mu.Unlock()
	if off.reg.actuationAllowed(adapter.Devin(), eligibleMatch, adapter.PinVerified) {
		t.Fatal("opt-in off must strip machine bytes regardless of pin proof")
	}
	unrecognized := NewManager(&config.Config{DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: "yes"}, gen.New(d), NewEventBus())
	unrecognized.pins.mu.Lock()
	unrecognized.pins.status["devin"] = adapter.PinVerified
	unrecognized.pins.mu.Unlock()
	if unrecognized.reg.actuationAllowed(adapter.Devin(), eligibleMatch, adapter.PinVerified) {
		t.Fatal("unrecognized opt-in values are off — only exactly \"on\" enables")
	}

	// Generic tiers are permanently display-only — nil adapter is the generic path.
	if m.reg.actuationAllowed(nil, eligibleMatch, adapter.PinVerified) {
		t.Fatal("generic heuristic tiers must never actuate")
	}

	// Confidence below high never actuates.
	medium := *eligibleMatch
	medium.Confidence = domain.ConfidenceMedium
	if m.reg.actuationAllowed(adapter.Devin(), &medium, adapter.PinVerified) {
		t.Fatal("medium confidence must not actuate")
	}

	// Freetext has no adapter-curated answer by construction.
	freetext := *eligibleMatch
	fp := *eligibleMatch.Prompt
	fp.Kind = domain.WaitFreetext
	freetext.Prompt = &fp
	if m.reg.actuationAllowed(adapter.Devin(), &freetext, adapter.PinVerified) {
		t.Fatal("freetext prompts must not actuate")
	}

	// Pin proof requirements — output-fixture verification is not input proof.
	outputOnly := inputPinOverrideAdapter{Adapter: adapter.Devin(), pin: adapter.AdapterPin{
		Tool: "devin", Constraint: ">=3000.15 <3000.16", VerifiedAt: "2026-11-30",
	}}
	if m.reg.actuationAllowed(outputOnly, eligibleMatch, adapter.PinVerified) {
		t.Fatal("output-fixture verification alone must not enable machine input")
	}
	if m.reg.actuationAllowed(adapter.Claude(), eligibleMatch, adapter.PinVerified) {
		t.Fatal("claude has no input verification date and must stay informational")
	}

	// Unknown live pin status degrades honestly.
	m.pins.mu.Lock()
	m.pins.status["devin"] = adapter.PinUnknown
	m.pins.mu.Unlock()
	if m.reg.actuationAllowed(adapter.Devin(), eligibleMatch, adapter.PinUnknown) {
		t.Fatal("unknown live pin status must not be actionable")
	}
}
