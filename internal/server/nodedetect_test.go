package server

import (
	"testing"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// Central projection must not collapse two semantically different prompts
// that share state/kind/evidence — once bytes can actuate, that collapse
// leaves a stale answer surface on screen.
func TestNodeDetectionKeyIncludesPromptFingerprint(t *testing.T) {
	det := &ncontrol.Detection{Kind: "option", Confidence: "high", Evidence: "same evidence"}
	fp1 := adapter.SemanticFingerprint(&adapter.StateMatch{Prompt: &adapter.Prompt{
		Title: "same title", Options: []adapter.PromptOption{{Label: "1 first", Input: "1\r"}},
	}})
	fp2 := adapter.SemanticFingerprint(&adapter.StateMatch{Prompt: &adapter.Prompt{
		Title: "same title", Options: []adapter.PromptOption{{Label: "1 second", Input: "1\r"}},
	}})
	if fp1 == "" || fp1 == fp2 {
		t.Fatalf("bad test fingerprints: %q vs %q", fp1, fp2)
	}
	k1 := nodeDetectionKey(det, "waiting-for-input", "verified", fp1)
	k2 := nodeDetectionKey(det, "waiting-for-input", "verified", fp2)
	if k1 == k2 {
		t.Fatal("central detection key deduped distinct prompt semantics")
	}
}
