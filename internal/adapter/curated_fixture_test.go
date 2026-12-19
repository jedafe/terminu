package adapter

import (
	"testing"

	"github.com/jedafe/terminu/internal/domain"
)

// Ref: .teos/specs/adapter-design.md §7/§8 — curated tool adapters.
// The 1.0/0.x fixture set is hypothesis transcripts (the §7 tables);
// devin/3000.15.14 and devin/3000.16.16 are real capture sets and carry
// the adapter's VerifiedAt pin; live PTY proofs carry InputVerifiedAt.

func assertOptionInputs(t *testing.T, opts []PromptOption, want []string) {
	t.Helper()
	if len(opts) != len(want) {
		t.Fatalf("options = %+v, want %d inputs", opts, len(want))
	}
	for i, o := range opts {
		if o.Input != want[i] {
			t.Fatalf("option %d input = %q, want %q (option %+v)", i, o.Input, want[i], o)
		}
	}
}

func TestClaudeMatches(t *testing.T) {
	a := Claude()
	for _, c := range []struct {
		proc string
		argv []string
		want bool
	}{
		{"claude", []string{"claude"}, true},
		{"node", []string{"node", "/usr/lib/claude/cli.js"}, true},
		{"bash", []string{"bash"}, false},
		{"claudex", []string{"claudex"}, false},
	} {
		if got := a.MatchesProcess(c.proc, c.argv); got != c.want {
			t.Errorf("match(%q,%v) = %v want %v", c.proc, c.argv, got, c.want)
		}
	}
}

func TestFixtureClaudePermission(t *testing.T) {
	s := replay(t, "fixtures/claude/1.0/permission.cast")
	m := Claude().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitPermission || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if len(m.Prompt.Options) != 3 || m.Prompt.Options[0].Hint != "1" {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1", "2", "3"})
	if m.Prompt.Title != "Do you want to proceed?" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if m.Evidence == "" {
		t.Fatal("evidence mandatory")
	}
}

func TestFixtureClaudeTrust(t *testing.T) {
	s := replay(t, "fixtures/claude/1.0/trust.cast")
	m := Claude().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitPermission || len(m.Prompt.Options) != 2 {
		t.Fatalf("match = %+v", m)
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1", "2"})
}

func TestFixtureCodexApproval(t *testing.T) {
	s := replay(t, "fixtures/codex/0.40/exec-approval.cast")
	m := Codex().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitPermission || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	want := []string{"y", "a", "n"}
	if len(m.Prompt.Options) != len(want) {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	for i, o := range m.Prompt.Options {
		if o.Hint != want[i] {
			t.Fatalf("option %d hint = %+v", i, o)
		}
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"y", "a", "n"})
}

func TestFixtureGeminiAllowExec(t *testing.T) {
	s := replay(t, "fixtures/gemini/0.1/allow-exec.cast")
	m := Gemini().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitPermission || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if len(m.Prompt.Options) != 3 || m.Prompt.Options[2].Hint != "3" {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1", "2", "3"})
}

func TestFixtureOpencodePermission(t *testing.T) {
	s := replay(t, "fixtures/opencode/0.1/permission.cast")
	m := Opencode().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitPermission || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if len(m.Prompt.Options) != 3 {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	// Position-mapped hints (spec §7.5: arrows, not keys).
	wantHints := []string{"Enter", "↓ 1 + Enter", "↓ 2 + Enter"}
	for i, o := range m.Prompt.Options {
		if o.Hint != wantHints[i] {
			t.Fatalf("option %d hint = %+v", i, o)
		}
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"", "", ""})
	// The modal sits mid-screen — outside DefaultScope(12)'s bottom
	// band: this is what scan_scope: full buys.
	if _, rows := s.Size(); m.Region.Y0 > rows-12 {
		t.Fatalf("match should sit above the default bottom band: %+v", m.Region)
	}
}

func TestFixtureOpencodeQuestion(t *testing.T) {
	s := replay(t, "fixtures/opencode/0.1/question.cast")
	m := Opencode().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitOption || len(m.Prompt.Options) != 3 {
		t.Fatalf("match = %+v", m)
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"", "", ""})
}

func TestFixtureDevinOptions(t *testing.T) {
	s := replay(t, "fixtures/devin/1.0/options.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitOption || len(m.Prompt.Options) != 3 {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Options[1].Hint != "2" {
		t.Fatalf("option 1 hint = %+v", m.Prompt.Options[1])
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1", "2", "3"})
}

func TestFixtureDevinFreetext(t *testing.T) {
	s := replay(t, "fixtures/devin/1.0/freetext.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitFreetext || m.Confidence != domain.ConfidenceMedium {
		t.Fatalf("match = %+v", m)
	}
}

func TestFixtureDevinLoginOptions3000(t *testing.T) {
	s := replay(t, "fixtures/devin/3000.15.14/login-options.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitOption || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Title != "How would you like to log in?" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if len(m.Prompt.Options) != 3 {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	for i, want := range []string{"1", "2", "3"} {
		if m.Prompt.Options[i].Hint != want {
			t.Fatalf("option %d hint = %+v", i, m.Prompt.Options[i])
		}
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1\r", "2\r", "3\r"})
	if !m.Prompt.Options[0].Default {
		t.Fatalf("selected first row should be default: %+v", m.Prompt.Options)
	}
	if m.Evidence == "" {
		t.Fatal("evidence mandatory")
	}
}

func TestFixtureDevinTrustOptions3000(t *testing.T) {
	s := replay(t, "fixtures/devin/3000.15.14/trust-options.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitOption || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Title != "Do you trust the authors of this directory?" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if len(m.Prompt.Options) != 2 || m.Prompt.Options[0].Hint != "1" || m.Prompt.Options[1].Hint != "2" {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1\r", "2\r"})
}

func TestFixtureDevinTokenEntry3000(t *testing.T) {
	s := replay(t, "fixtures/devin/3000.15.14/token-entry.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitFreetext || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Title != "Code:" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if m.Evidence == "" {
		t.Fatal("evidence mandatory")
	}
}

func TestFixtureDevinLoginOptions300016(t *testing.T) {
	s := replay(t, "fixtures/devin/3000.16.16/login-options.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitOption || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Title != "How would you like to log in?" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if len(m.Prompt.Options) != 3 {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1\r", "2\r", "3\r"})
	if !m.Prompt.Options[0].Default {
		t.Fatalf("selected first row should be default: %+v", m.Prompt.Options)
	}
	if m.Evidence == "" {
		t.Fatal("evidence mandatory")
	}
}

func TestFixtureDevinLoginOptions300017(t *testing.T) {
	s := replay(t, "fixtures/devin/3000.17.20/login-options.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitOption || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Title != "How would you like to log in?" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if len(m.Prompt.Options) != 3 {
		t.Fatalf("options = %+v", m.Prompt.Options)
	}
	assertOptionInputs(t, m.Prompt.Options, []string{"1\r", "2\r", "3\r"})
	if !m.Prompt.Options[0].Default {
		t.Fatalf("selected first row should be default: %+v", m.Prompt.Options)
	}
	if m.Evidence == "" {
		t.Fatal("evidence mandatory")
	}
}

func TestFixtureDevinTokenEntry300016(t *testing.T) {
	s := replay(t, "fixtures/devin/3000.16.16/token-entry.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitFreetext || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Title != "Code:" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if m.Evidence == "" {
		t.Fatal("evidence mandatory")
	}
}

func TestFixtureDevinTokenEntry300017(t *testing.T) {
	s := replay(t, "fixtures/devin/3000.17.20/token-entry.cast")
	m := Devin().Detect(s, ctx())
	if m == nil {
		t.Fatal("no match")
	}
	if m.Kind != domain.WaitFreetext || m.Confidence != domain.ConfidenceHigh {
		t.Fatalf("match = %+v", m)
	}
	if m.Prompt.Title != "Code:" {
		t.Fatalf("title = %q", m.Prompt.Title)
	}
	if m.Evidence == "" {
		t.Fatal("evidence mandatory")
	}
}

func TestDevinPinCoversCapturedVersion(t *testing.T) {
	pin := Devin().Pin()
	if pin.VerifiedAt == "" {
		t.Fatal("captured devin fixture set must carry VerifiedAt")
	}
	for _, version := range []string{"3000.15.14", "3000.16.16", "3000.17.20"} {
		if !Satisfies(pin.Constraint, version) {
			t.Fatalf("pin constraint %q does not cover captured version %s", pin.Constraint, version)
		}
	}
	if pin.InputVerifiedAt == "" {
		t.Fatal("live PTY input proof for the captured version must carry InputVerifiedAt")
	}
}

// v3000 output enumerations are negative evidence: the CLI renders plans,
// todos, and markdown ordered lists in the same bottom region menus use.
// They must return nil unless the verified menu chrome is present.
func TestFixtureDevinOutputEnumerations3000Negative(t *testing.T) {
	for _, f := range []string{
		"fixtures/devin/3000.15.14neg/markdown-list.cast",
		"fixtures/devin/3000.15.14neg/todo-list.cast",
	} {
		s := replay(t, f)
		if m := Devin().Detect(s, ctx()); m != nil {
			t.Errorf("%s: output enumeration matched: %+v", f, m)
		}
	}
}

// Negative fixtures: a busy screen must never fabricate a prompt card
// (§8.4 — false-positive cost is a wrong card over a live session).
func TestCuratedNegatives(t *testing.T) {
	for _, a := range []Adapter{Claude(), Codex(), Gemini(), Opencode(), Devin(), Aider()} {
		s := replay(t, "fixtures/generic/g4/idle.cast") // log scroll + bare $
		if m := a.Detect(s, ctx()); m != nil {
			t.Errorf("%s matched a busy log screen: %+v", a.Pin().Tool, m)
		}
	}
}
