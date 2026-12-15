package inputproof

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/screen"
)

// proofShellAdapter is intentionally outside internal/adapter: it gives
// the harness a synthetic target whose exact input bytes are controlled by
// the test. The child process is still a real executable behind a real PTY.
type proofShellAdapter struct {
	input      string
	constraint string
}

func (proofShellAdapter) MatchesProcess(proc string, argv []string) bool { return proc == "proofshell" }
func (a proofShellAdapter) Pin() adapter.AdapterPin {
	constraint := a.constraint
	if constraint == "" {
		constraint = ">=1.0 <2.0"
	}
	return adapter.AdapterPin{Tool: "proofshell", Constraint: constraint, VerifiedAt: "2026-01-01"}
}
func (a proofShellAdapter) Detect(s adapter.ScreenView, ctx *adapter.SessionCtx) *adapter.StateMatch {
	_, rows := s.Size()
	for y := 0; y < rows; y++ {
		if !strings.Contains(s.RowText(y), "Choose one?") {
			continue
		}
		return &adapter.StateMatch{
			State: domain.StateWaitingForInput, Kind: domain.WaitOption, Confidence: domain.ConfidenceHigh,
			Prompt: &adapter.Prompt{
				Kind: domain.WaitOption, Title: "Choose one?",
				Options: []adapter.PromptOption{
					{Label: "1 First", Hint: "1", Input: "1\r"},
					{Label: "2 Second", Hint: "2", Input: a.input},
				},
			},
			Region: adapter.Region{Y0: y, Y1: y + 3}, Evidence: "synthetic proof menu",
		}
	}
	return nil
}

func intPtr(v int) *int { return &v }

func writeProofShell(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proofshell")
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo proofshell 1.2.3
  exit 0
fi
printf 'Choose one?\n'
printf '❭ 1 First\n'
printf '  2 Second\n'
printf '↑↓ select · ↵ confirm · esc cancel\n'
IFS= read -r answer
if [ "$answer" = Z ]; then
  printf 'SECOND-CONSUMED\n'
  exit 0
fi
printf 'WRONG-INPUT\n'
exit 1
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func proofScenario() Scenario {
	return Scenario{
		Name:      "synthetic-exact-input",
		Tool:      "proofshell",
		Prompt:    PromptSelector{Kind: "option", TitleContains: "choose one"},
		Option:    OptionSelector{Index: 1, LabelContains: "second"},
		Expect:    Expectation{TextContains: "SECOND-CONSUMED", Exit: true, ExitCode: intPtr(0), TimeoutMS: 2500},
		TimeoutMS: 3000,
	}
}

func TestRunProofsExactInputThroughRealPTY(t *testing.T) {
	binary := writeProofShell(t)
	castPath := filepath.Join(t.TempDir(), "proof.cast")
	proof, err := Run(context.Background(), proofScenario(), Options{
		Binary:   binary,
		Adapter:  proofShellAdapter{input: "Z\r"},
		CastPath: castPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if proof.Input != "Z\r" || proof.InputHex != "5a0d" || proof.BinaryVersion != "1.2.3" || !proof.VersionSatisfiesPin || len(proof.BinarySHA256) != 64 {
		t.Fatalf("proof = %+v", proof)
	}
	if !proof.Exited || proof.ExitCode != 0 {
		t.Fatalf("process state = exited %v code %d", proof.Exited, proof.ExitCode)
	}
	if !strings.Contains(proof.AfterText, "SECOND-CONSUMED") || !strings.Contains(proof.BeforeText, "Choose one?") {
		t.Fatalf("proof excerpts missing evidence: before=%q after=%q", proof.BeforeText, proof.AfterText)
	}

	castBytes, err := os.ReadFile(castPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(castBytes)), "\n")
	if len(lines) < 3 {
		t.Fatalf("cast has %d lines", len(lines))
	}
	var header map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &header); err != nil || header["version"] != float64(2) {
		t.Fatalf("cast header = %v / %v", header, err)
	}
	inputEvents := 0
	for _, line := range lines[1:] {
		var ev []any
		if err := json.Unmarshal([]byte(line), &ev); err == nil && len(ev) == 3 && ev[1] == "i" && ev[2] == "Z\r" {
			inputEvents++
		}
	}
	if inputEvents != 1 {
		t.Fatalf("proof input events = %d, cast=%s", inputEvents, castBytes)
	}
}

func TestRunRejectsInputThatDoesNotProducePostcondition(t *testing.T) {
	binary := writeProofShell(t)
	_, err := Run(context.Background(), proofScenario(), Options{
		Binary:  binary,
		Adapter: proofShellAdapter{input: "Y\r"},
	})
	if err == nil || !strings.Contains(err.Error(), "postcondition") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunRejectsOptionWithoutExactInput(t *testing.T) {
	binary := writeProofShell(t)
	_, err := Run(context.Background(), proofScenario(), Options{
		Binary:  binary,
		Adapter: proofShellAdapter{input: ""},
	})
	if err == nil || !strings.Contains(err.Error(), "no exact input") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunRejectsVersionOutsidePin(t *testing.T) {
	binary := writeProofShell(t)
	_, err := Run(context.Background(), proofScenario(), Options{
		Binary:  binary,
		Adapter: proofShellAdapter{input: "Z\r", constraint: "<1.2"},
	})
	if err == nil || !strings.Contains(err.Error(), "does not satisfy pin constraint") {
		t.Fatalf("err = %v", err)
	}
}

func TestTerminalResponderAnswersCursorAndColorQueries(t *testing.T) {
	scr := screen.New(80, 24, 10)
	var replies []string
	r := &terminalResponder{}
	r.feed([]byte("prefix\x1b[6n\x1b]11;?\x07\x1b[?u"), scr, func(b []byte) { replies = append(replies, string(b)) })
	if len(replies) != 3 || replies[0] != "\x1b[1;1R" || !strings.HasPrefix(replies[1], "\x1b]11;rgb:") || replies[2] != "\x1b[?0u" {
		t.Fatalf("replies = %q", replies)
	}
}

func TestTerminalResponderJoinsSplitQuery(t *testing.T) {
	scr := screen.New(80, 24, 10)
	var replies []string
	r := &terminalResponder{}
	write := func(b []byte) { replies = append(replies, string(b)) }
	r.feed([]byte("abc\x1b["), scr, write)
	if len(replies) != 0 {
		t.Fatalf(" premature replies = %q", replies)
	}
	r.feed([]byte("6n"), scr, write)
	if len(replies) != 1 || replies[0] != "\x1b[1;1R" {
		t.Fatalf("replies = %q", replies)
	}
}

func TestWaitForHonorsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitFor(ctx, time.Second, func() bool { return false }); err != context.Canceled {
		t.Fatalf("err = %v", err)
	}
}
