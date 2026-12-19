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

// A foreground rebind under byte-identical prompt semantics is still a
// detection transition: the generic tier can present the same visible
// prompt shape for two different programs, and the projected process
// truth must follow the binding (the node's own key carries the same
// dimensions for the same reason).
func TestNodeDetectionKeyIncludesProcessAndTool(t *testing.T) {
	fp := adapter.SemanticFingerprint(&adapter.StateMatch{Prompt: &adapter.Prompt{
		Title: "continue?", Options: []adapter.PromptOption{{Label: "y"}},
	}})
	base := &ncontrol.Detection{Kind: "confirm", Confidence: "medium", Evidence: "same evidence",
		Process: &ncontrol.DetectionProcess{PID: 10, PGID: 10, Name: "python3"}}
	rebound := &ncontrol.Detection{Kind: "confirm", Confidence: "medium", Evidence: "same evidence",
		Process: &ncontrol.DetectionProcess{PID: 20, PGID: 20, Name: "node"}}
	if nodeDetectionKey(base, "waiting-for-input", "", fp) == nodeDetectionKey(rebound, "waiting-for-input", "", fp) {
		t.Fatal("central detection key deduped a foreground rebind under identical prompt semantics")
	}
	toolA := &ncontrol.Detection{Kind: "option", Confidence: "high", Evidence: "e", Tool: "devin",
		Process: &ncontrol.DetectionProcess{PID: 10, PGID: 10, Name: "devin"}}
	toolB := &ncontrol.Detection{Kind: "option", Confidence: "high", Evidence: "e", Tool: "claude",
		Process: &ncontrol.DetectionProcess{PID: 10, PGID: 10, Name: "devin"}}
	if nodeDetectionKey(toolA, "waiting-for-input", "verified", fp) == nodeDetectionKey(toolB, "waiting-for-input", "verified", fp) {
		t.Fatal("central detection key deduped a tool rebind")
	}
}
