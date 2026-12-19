//go:build linux

// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — the node-target
// end-to-end proofs. The classification crosses the real machine channel
// and the genuine host IPC — central → control → host → control →
// central — nothing mocked; the session runs on a real PTY and the
// evidence is the kernel's own line discipline and process table.
package e2e

import (
	"fmt"
	"testing"
	"time"
)

// spawnNodeInsertRig stands up the full central+node pair with one live
// session — the shared starting point of every node insert proof.
func spawnNodeInsertRig(t *testing.T, shell string) (*centralRig, string) {
	t.Helper()
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	waitFor(t, "node channel online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":%q}`, node.nodeID, shell))
	if code != 201 {
		t.Fatalf("spawn: status %d — %v", code, out)
	}
	sessObj, _ := out["session"].(map[string]any)
	sessID, _ := sessObj["id"].(string)
	if sessID == "" {
		t.Fatalf("spawn response missing session id: %v", out)
	}
	waitFor(t, "session working", 10*time.Second, func() bool {
		code, out := central.do("GET", "/api/sessions/"+sessID, "")
		if code != 200 {
			return false
		}
		st, _ := out["state"].(string)
		return st == "working"
	})
	return central, sessID
}

// The flagship node proof: cat — a canonical reader — runs on the remote
// PTY, the invocation's classify round trip crosses both ordered hops,
// and the positive answer is the structural-safety class. The inserted
// payload then provably sits editable in the kernel line buffer exactly
// as it does on a local target — one taxonomy, two evaluation sites, the
// same wire-visible truth.
func TestInsertNodeCanonicalReader(t *testing.T) {
	central, sessID := spawnNodeInsertRig(t, "/bin/sh")
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	writeInput(t, ws, "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return col.contains("warm") })
	writeInput(t, ws, "cat\n")
	time.Sleep(700 * time.Millisecond)

	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "NODEMARK"})
	waitFor(t, "insert result", 8*time.Second, func() bool {
		return col.ctlOfType("insert_result") != nil
	})
	grant := col.ctlOfType("insert_result")
	if grant["outcome"] != "applied" {
		t.Fatalf("outcome = %v reason %v, want applied/canonical_input", grant["outcome"], grant["reason"])
	}
	if grant["context"] != "canonical_input" {
		t.Fatalf("context = %v, want canonical_input", grant["context"])
	}

	// the browser half of the dance — then the editability proof: the
	// payload plus a suffix must read as ONE line, impossible if any
	// commit byte rode along
	writeInput(t, ws, "NODEMARK")
	writeInput(t, ws, " TAILED\n")
	waitFor(t, "edited-then-committed line", 10*time.Second, func() bool {
		return col.contains("NODEMARK TAILED")
	})
}

// The negative half: a raw-mode non-shell reader on the node denies, and
// the denial crosses the same round trip rather than falling out of a
// timeout — distinguishable by its promptness, but proven here simply by
// the denial reason arriving at all.
func TestInsertNodeRawReaderDenies(t *testing.T) {
	central, sessID := spawnNodeInsertRig(t, "/bin/sh")
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	writeInput(t, ws, "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return col.contains("warm") })
	writeInput(t, ws, "python3 -c 'import tty,sys; tty.setraw(0); sys.stdin.read(1)'\n")
	time.Sleep(1200 * time.Millisecond)

	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "NEVERLAND"})
	waitFor(t, "insert result", 8*time.Second, func() bool {
		return col.ctlOfType("insert_result") != nil
	})
	m := col.ctlOfType("insert_result")
	if m["outcome"] != "denied" {
		t.Fatalf("outcome = %v, want denied", m["outcome"])
	}
	if m["reason"] != "foreground_not_shell" {
		t.Fatalf("reason = %v, want foreground_not_shell", m["reason"])
	}
}

// Node shell-line-editing matrix proof: zsh ZLE on the node-local PTY
// presents ICANON-off/ECHO-off, control classifies it through the real
// host round trip, and the inserted partial command remains editable —
// the suffix completes one contiguous printf command rather than a second
// input line.
func TestInsertNodeShellLineEditing(t *testing.T) {
	central, sessID := spawnNodeInsertRig(t, "/bin/zsh")
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	// ZLE startup is real process scheduling; the classify round trip is
	// the proof, so give the shell a moment to reach its line editor.
	time.Sleep(1200 * time.Millisecond)
	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "printf NODE"})
	waitFor(t, "insert result", 8*time.Second, func() bool {
		return col.ctlOfType("insert_result") != nil
	})
	grant := col.ctlOfType("insert_result")
	if grant["outcome"] != "applied" {
		t.Fatalf("outcome = %v reason %v, want applied/shell_line_editing", grant["outcome"], grant["reason"])
	}
	if grant["context"] != "shell_line_editing" {
		t.Fatalf("context = %v, want shell_line_editing", grant["context"])
	}

	writeInput(t, ws, "printf NODE")
	writeInput(t, ws, "MARK\n")
	waitFor(t, "edited-then-committed zsh line", 10*time.Second, func() bool {
		return col.contains("NODEMARK")
	})
}
