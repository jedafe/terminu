// Ref: §15 — node-control owns bounded metadata-only diagnostic journals.
// The journal machinery existed but was never wired — `var _ = journal.Open`
// was the compile-satisfying evidence. This test proves the wiring is real:
// a started node's journal exists in the spec's exact layout with lifecycle
// content, and private key material never appears in it.
package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNodeDiagnosticJournalWired(t *testing.T) {
	central := startCentral(t)
	node := startNode(t, central.createEnrollment())
	waitFor(t, "node reconciled", 15*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})
	journalPath := filepath.Join(node.dir, "journals", "control", "control.log")
	buf, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("control journal missing at the spec layout path: %v", err)
	}
	content := string(buf)
	for _, want := range []string{"control_start", "central_connected"} {
		if !strings.Contains(content, want) {
			t.Fatalf("journal missing lifecycle event %q — content:\n%s", want, content)
		}
	}
	// metadata-only discipline: the node id is identity, not secret, but
	// key material and bundle secrets must never appear
	if strings.Contains(content, "PRIVATE KEY") || strings.Contains(content, "secret") {
		t.Fatal("journal carries secret-adjacent material — metadata-only discipline violated")
	}
	// permissions: the journal is mode 0600, never world-readable
	st, err := os.Stat(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0600 {
		t.Fatalf("journal mode = %o, want exactly 0600", st.Mode().Perm())
	}
}
