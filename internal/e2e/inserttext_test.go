// Ref: .teos/adr/ADR-015-insert-no-enter.md — the end-to-end contract
// proof: a validated invocation types operator-authored text into an
// eligible context WITHOUT a trailing Enter, so it lands editable in the
// line buffer and nothing executes until the operator commits; a denied
// context delivers nothing at all. The dance is the catalogued one —
// declare, grant, then ordinary input bytes — driven here exactly as the
// browser drives it.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// insertAuditRows reads the broker evidence straight from the audit
// store — the operator API gatekeeps /api/audit to admin, and the truth
// under test is the row itself, not its projection.
func insertAuditRows(t *testing.T, central *soakCentral) []auditRow {
	t.Helper()
	rows, err := central.q.ListAudit(context.Background(), 200)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	var out []auditRow
	for _, r := range rows {
		if r.Action != "session.insert_text" {
			continue
		}
		row := auditRow{Actor: r.Actor, Action: r.Action, Target: r.Target, Result: r.Result}
		var argv []string
		if json.Unmarshal([]byte(r.Argv), &argv) == nil {
			row.Argv = argv
		}
		out = append(out, row)
	}
	return out
}

func sendCtlFrame(t *testing.T, ws *websocket.Conn, frame map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	buf, _ := json.Marshal(frame)
	if err := ws.Write(ctx, websocket.MessageText, buf); err != nil {
		t.Fatalf("ctl write: %v", err)
	}
}

func spawnLocalSession(t *testing.T, central *soakCentral, shell string) string {
	t.Helper()
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"local","shell":%q}`, shell))
	if code != 201 {
		t.Fatalf("spawn local: %d — %v", code, out)
	}
	// local spawns answer with the session object directly (the node
	// spawn nests it under "session" with dispatch truth)
	id, _ := out["id"].(string)
	if id == "" {
		if sess, ok := out["session"].(map[string]any); ok {
			id, _ = sess["id"].(string)
		}
	}
	if id == "" {
		t.Fatalf("spawn response missing session id: %v", out)
	}
	return id
}

func TestInsertTypesWithoutEnterAndNeverExecutesEarly(t *testing.T) {
	central := startSoakCentral(t)
	sessID := spawnLocalSession(t, central, "/bin/zsh")
	waitFor(t, "session working", 10*time.Second, func() bool {
		_, o := central.do("GET", "/api/sessions/"+sessID, "")
		return o["state"] == "working"
	})
	ws, err := central.attachSession(sessID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	writeInput(t, ws, "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return col.contains("warm") })
	// the managed zsh prompt is two lines ending in a bare "$ " and
	// redraws after every command — the second occurrence is positive
	// proof ZLE re-engaged. Without this the invocation races the
	// canonical-mode window while zsh is mid-transition back from running
	// the echo, and the classifier honestly answers canonical_input for
	// that instant.
	waitFor(t, "zsh back at the line editor", 10*time.Second, func() bool {
		return col.count("$ ") >= 2
	})

	// the invocation: payload is a complete command — if even one byte of
	// commit ever rode along, it would execute immediately
	// the invocation carries the correlation token — the server must
	// echo it verbatim on the answer, because attribution is a wire fact
	// rather than an emergent property of client discipline
	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "echo INSERTEDMARK", "op_id": "ins_e2eecho"})
	waitFor(t, "applied grant", 5*time.Second, func() bool {
		m := col.ctlOfType("insert_result")
		return m != nil && m["outcome"] == "applied"
	})
	grant := col.ctlOfType("insert_result")
	if grant["context"] != "shell_line_editing" {
		t.Fatalf("evidence class = %v, want shell_line_editing at a zsh prompt", grant["context"])
	}
	if grant["op_id"] != "ins_e2eecho" {
		t.Fatalf("op_id echo = %v, want ins_e2eecho — wire attribution broken", grant["op_id"])
	}

	// the browser half of the dance: bytes flow as ordinary input only
	// after the grant
	writeInput(t, ws, "echo INSERTEDMARK")
	waitFor(t, "inserted text visible in the line editor", 10*time.Second, func() bool {
		return col.contains("INSERTEDMARK")
	})

	// the command must NOT have executed: completing the line with a
	// suffix makes the executed output differ from the inserted text —
	// proof the payload sat editable and uncommitted in the line buffer
	writeInput(t, ws, " TAILED\n")
	waitFor(t, "edited-then-committed output", 10*time.Second, func() bool {
		return col.contains("INSERTEDMARK TAILED")
	})

	// the brokered invocation evidence exists, carries class + byte count
	// — and the payload content is nowhere in it
	var rows []auditRow
	waitFor(t, "insert audit row", 5*time.Second, func() bool {
		rows = insertAuditRows(t, central)
		return len(rows) == 1
	})
	if len(rows[0].Argv) != 2 || rows[0].Argv[0] != "shell_line_editing" || rows[0].Argv[1] != "17" {
		t.Fatalf("audit argv = %v, want [shell_line_editing 17]", rows[0].Argv)
	}
	if rows[0].Result != "invoked" {
		t.Fatalf("audit result = %v, want invoked", rows[0].Result)
	}
}

func TestInsertDeniesInImmediateKeyContext(t *testing.T) {
	central := startSoakCentral(t)
	sessID := spawnLocalSession(t, central, "/bin/zsh")
	waitFor(t, "session working", 10*time.Second, func() bool {
		_, o := central.do("GET", "/api/sessions/"+sessID, "")
		return o["state"] == "working"
	})
	ws, err := central.attachSession(sessID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	writeInput(t, ws, "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return col.contains("warm") })

	// park the shell in a raw non-shell reader — the TUI evidence shape
	writeInput(t, ws, "python3 -c 'import tty,sys; tty.setraw(0); sys.stdin.read(1)'\n")
	time.Sleep(1500 * time.Millisecond)

	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "echo NEVERLAND"})
	waitFor(t, "denial", 5*time.Second, func() bool {
		m := col.ctlOfType("insert_result")
		return m != nil && m["outcome"] == "denied"
	})
	m := col.ctlOfType("insert_result")
	if m["reason"] != "foreground_not_shell" {
		t.Fatalf("denial reason = %v, want foreground_not_shell", m["reason"])
	}

	// the honest client sends nothing after a denial — and even if bytes
	// did flow, nothing here is the server's doing: the audit log carries
	// no insert invocation for this session at all
	if rows := insertAuditRows(t, central); len(rows) != 0 {
		t.Fatalf("a denied invocation must write no audit row: %v", rows)
	}
}

func TestInsertRejectsCommitBytesBeforeAnyContextWork(t *testing.T) {
	central := startSoakCentral(t)
	sessID := spawnLocalSession(t, central, "/bin/zsh")
	waitFor(t, "session working", 10*time.Second, func() bool {
		_, o := central.do("GET", "/api/sessions/"+sessID, "")
		return o["state"] == "working"
	})
	ws, err := central.attachSession(sessID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	writeInput(t, ws, "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return col.contains("warm") })

	// a payload carrying a newline is not an insert — it is a paste that
	// commits, and the sanitizer refuses it before classification runs
	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "echo x\n"})
	waitFor(t, "control-byte denial", 5*time.Second, func() bool {
		m := col.ctlOfType("insert_result")
		return m != nil && m["outcome"] == "denied" && m["reason"] == "payload_control_bytes"
	})
}
