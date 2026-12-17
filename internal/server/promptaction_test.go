package server

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
)

// ADR-014: prompt-action invocation evidence — written exactly when the
// operator opt-in is on, carrying tool-independent invocation truth
// (kind/label/mode), never answer bytes; malformed evidence writes nothing
// because a row that lies is worse than no row.

func promptActionFixture(t *testing.T, actions string) (*Server, *gen.Queries, func()) {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	q := gen.New(d)
	cfg := &config.Config{DataDir: t.TempDir(), LocalTargetMode: "container", PromptActions: actions}
	s := &Server{cfg: cfg, q: q, br: broker.New(q)}
	return s, q, func() { _ = d.Close() }
}

func promptAnswerRows(t *testing.T, q *gen.Queries) []string {
	t.Helper()
	rows, err := q.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatalf("read audit: %v", err)
	}
	var actions []string
	for _, r := range rows {
		if r.Action == "session.prompt_answer" {
			actions = append(actions, r.Actor+"|"+r.Target+"|"+r.Argv+"|"+r.Result)
		}
	}
	return actions
}

func TestPromptAnswerAuditWrittenWhenOptedIn(t *testing.T) {
	s, q, cleanup := promptActionFixture(t, "on")
	defer cleanup()
	actor := &auth.Principal{Username: "operator", Role: "operator", UserID: 1}
	s.auditPromptAnswer(context.Background(), actor, "sess-1", ctl{Kind: "option", Label: "2. token", Mode: "insert"})
	rows := promptAnswerRows(t, q)
	if len(rows) != 1 {
		t.Fatalf("rows = %v, want exactly one", rows)
	}
	var argv []string
	row := rows[0]
	if !strings.HasPrefix(row, "operator|sess-1|") || !strings.HasSuffix(row, "|invoked") {
		t.Fatalf("row shape: %q", row)
	}
	// argv is the canonical JSON array [kind, label, mode]
	jsonPart := row[len("operator|sess-1|") : len(row)-len("|invoked")]
	if err := json.Unmarshal([]byte(jsonPart), &argv); err != nil {
		t.Fatalf("argv not canonical JSON: %q", jsonPart)
	}
	if len(argv) != 3 || argv[0] != "option" || argv[1] != "2. token" || argv[2] != "insert" {
		t.Fatalf("argv = %v", argv)
	}
}

func TestPromptAnswerAuditSilentWhenOptedOut(t *testing.T) {
	s, q, cleanup := promptActionFixture(t, "off")
	defer cleanup()
	actor := &auth.Principal{Username: "operator", Role: "operator", UserID: 1}
	s.auditPromptAnswer(context.Background(), actor, "sess-1", ctl{Kind: "option", Label: "1. yes", Mode: "send"})
	if rows := promptAnswerRows(t, q); len(rows) != 0 {
		t.Fatalf("opt-out deployment must write no rows: %v", rows)
	}
	// unrecognized values are off (ADR-014)
	s.cfg.PromptActions = "yes"
	s.auditPromptAnswer(context.Background(), actor, "sess-1", ctl{Kind: "option", Label: "1. yes", Mode: "send"})
	if rows := promptAnswerRows(t, q); len(rows) != 0 {
		t.Fatalf("unrecognized opt-in must be off: %v", rows)
	}
}

func TestPromptAnswerMalformedEvidenceWritesNothing(t *testing.T) {
	s, q, cleanup := promptActionFixture(t, "on")
	defer cleanup()
	actor := &auth.Principal{Username: "operator", Role: "operator", UserID: 1}
	for _, m := range []ctl{
		{Kind: "", Label: "1. yes", Mode: "send"},     // missing kind
		{Kind: "option", Label: "", Mode: "send"},     // missing label
		{Kind: "option", Label: "1. yes", Mode: "ye"}, // invented mode
		{Kind: "option", Label: "1. yes", Mode: ""},   // missing mode
	} {
		s.auditPromptAnswer(context.Background(), actor, "sess-1", m)
	}
	if rows := promptAnswerRows(t, q); len(rows) != 0 {
		t.Fatalf("malformed evidence wrote rows: %v", rows)
	}
}

func TestPromptAnswerLabelBounded(t *testing.T) {
	s, q, cleanup := promptActionFixture(t, "on")
	defer cleanup()
	actor := &auth.Principal{Username: "operator", Role: "operator", UserID: 1}
	long := strings.Repeat("x", 400)
	s.auditPromptAnswer(context.Background(), actor, "sess-1", ctl{Kind: "option", Label: long, Mode: "send"})
	rows := promptAnswerRows(t, q)
	if len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
	var argv []string
	jsonPart := rows[0][len("operator|sess-1|") : len(rows[0])-len("|invoked")]
	if err := json.Unmarshal([]byte(jsonPart), &argv); err != nil {
		t.Fatalf("argv: %v", err)
	}
	if len(argv[1]) != 200 {
		t.Fatalf("label len = %d, want bounded 200", len(argv[1]))
	}
}

// The central half of the node-actuation gate: opt-in, confidence floor,
// eligible kind — pin proof itself is node-side truth.
func TestNodeActuationPolicy(t *testing.T) {
	eligible := &adapter.StateMatch{
		State:      domain.StateWaitingForInput,
		Confidence: domain.ConfidenceHigh,
		Prompt:     &adapter.Prompt{Kind: domain.WaitOption, Title: "t", Options: []adapter.PromptOption{{Label: "1", Input: "1\r"}}},
	}
	if !nodeActuationAllowed(true, eligible) {
		t.Fatal("eligible high-confidence option must pass when opted in")
	}
	if nodeActuationAllowed(false, eligible) {
		t.Fatal("opt-in off must strip")
	}
	medium := *eligible
	medium.Confidence = domain.ConfidenceMedium
	if nodeActuationAllowed(true, &medium) {
		t.Fatal("medium confidence must not actuate")
	}
	ft := *eligible
	fp := *eligible.Prompt
	fp.Kind = domain.WaitFreetext
	ft.Prompt = &fp
	if nodeActuationAllowed(true, &ft) {
		t.Fatal("freetext must not actuate")
	}
	if nodeActuationAllowed(true, nil) {
		t.Fatal("nil match must not actuate")
	}

	// strip copies — never mutates the adapter/frame truth
	in := &adapter.StateMatch{
		Prompt: &adapter.Prompt{Kind: domain.WaitOption, Options: []adapter.PromptOption{{Label: "1", Input: "1\r", Hint: "1"}}},
	}
	out := stripNodePromptInputs(in)
	if out.Prompt.Options[0].Input != "" || in.Prompt.Options[0].Input != "1\r" {
		t.Fatalf("strip must copy: out=%+v in=%+v", out.Prompt.Options[0], in.Prompt.Options[0])
	}
	if out.Prompt.Options[0].Hint != "1" {
		t.Fatal("hints survive the strip — they are display text")
	}
}
