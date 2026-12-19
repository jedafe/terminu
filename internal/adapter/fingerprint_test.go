package adapter

import (
	"testing"

	"github.com/jedafe/terminu/internal/domain"
)

func fpTestMatch(label, input string) *StateMatch {
	return &StateMatch{
		State: domain.StateWaitingForInput,
		Kind:  domain.WaitOption,
		Prompt: &Prompt{
			Kind:    domain.WaitOption,
			Title:   "Proceed?",
			Options: []PromptOption{{Label: label, Input: input, Hint: "1", Default: true}},
		},
	}
}

func TestSemanticFingerprintDistinguishesActuationSemantics(t *testing.T) {
	base := SemanticFingerprint(fpTestMatch("1 yes", "1\r"))
	if base == "" {
		t.Fatal("prompt fingerprint empty")
	}
	if got := SemanticFingerprint(fpTestMatch("1 yes", "1\r")); got != base {
		t.Fatal("same semantic prompt fingerprinted differently")
	}
	if got := SemanticFingerprint(fpTestMatch("1 no", "1\r")); got == base {
		t.Fatal("label change deduped into stale prompt identity")
	}
	if got := SemanticFingerprint(fpTestMatch("1 yes", "2\r")); got == base {
		t.Fatal("input-byte change deduped into stale actuation identity")
	}
	if got := SemanticFingerprint(nil); got != "" {
		t.Fatalf("nil match fingerprint = %q, want empty", got)
	}
	if len(base) != 64 {
		t.Fatalf("sha256 hex fingerprint length = %d, want bounded 64", len(base))
	}
}
