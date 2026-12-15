package nctrl

import (
	"os"
	"testing"
)

// The transient host service must carry the effective state dir plus
// exactly the operator-chosen TU_NODE_* values — never other
// environment, never duplicates.
func TestHostEnvPropagation(t *testing.T) {
	t.Setenv("TU_NODE_SESSION_BUFFER_KB", "2048")
	t.Setenv("TU_NODE_STATE_DIR", "/should-not-duplicate")
	t.Setenv("UNRELATED_VAR", "x")
	env := hostEnvPropagation("/effective/state")
	if env[0] != "TU_NODE_STATE_DIR=/effective/state" {
		t.Fatalf("effective state dir must lead: %v", env)
	}
	var sawBuffer bool
	for _, e := range env {
		if e == "UNRELATED_VAR=x" {
			t.Fatal("unrelated env leaked into host propagation")
		}
		if e == "TU_NODE_SESSION_BUFFER_KB=2048" {
			sawBuffer = true
		}
	}
	if !sawBuffer {
		t.Fatal("operator-chosen resource cap missing from propagation")
	}
	count := 0
	for _, e := range env {
		if len(e) >= 17 && e[:17] == "TU_NODE_STATE_DIR" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("state dir entries = %d — effective value must win exactly once", count)
	}
	_ = os.Environ // keep os import if unused in future edits
}
