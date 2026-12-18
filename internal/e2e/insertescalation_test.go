//go:build linux

// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2 — the escalation
// provenance regression. The composer class asserts a recognized agent's
// composer, and the only evidence that carries that recognition is the
// pinned adapter's OWN detection. A bound adapter that does not match
// the current screen plus a generic-tier freetext hit is exactly the
// misfire shape — a '?'-suffixed dialog any tool can print — and it must
// resolve to the base denial, never to agent_composer. Proven end to end
// because the bug lived precisely in the tier-fallthrough wiring: the
// pin is verified, the binding is real, and only the match provenance
// decides.
package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeDevinDialogSrc is the misfire shape exactly: the measured composer
// line discipline (raw, echo-off — no structural class applies) and a
// verified pin, but the screen is a non-composer dialog the adapter
// does not recognize — whose last line ends in '?', the generic G3
// freetext bait. Positive classification here means the generic tier
// leaked across the escalation boundary.
const fakeDevinDialogSrc = `package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("devin 3000.16.0")
		return
	}
	var t syscall.Termios
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5401, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	t.Lflag &^= 0xA // ICANON|ECHO
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5402, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	fmt.Print("Update available — install now?\r\n")
	for {
		time.Sleep(time.Hour)
	}
}
`

func TestInsertNodeComposerGenericMatchNeverClassifies(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(tmp+"/main.go", []byte(fakeDevinDialogSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	exePath := tmp + "/devin"
	cmd := exec.Command("go", "build", "-o", exePath, tmp+"/main.go")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v — %s", err, out)
	}

	central, sessID := spawnNodeInsertRig(t, "/bin/sh")
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	if err := ws.Write(context.Background(), websocket.MessageBinary,
		[]byte("exec "+exePath+"\n")); err != nil {
		t.Fatalf("exec write: %v", err)
	}

	// the full precondition chain must hold — binding plus verified pin —
	// so the ONLY thing standing between the invocation and a positive
	// composer class is the match provenance under test
	waitFor(t, "pin verified in the agents projection", 20*time.Second, func() bool {
		tool, pin, ok := agentsPinStatus(t, central, sessID)
		return ok && tool == "devin" && pin == "verified"
	})

	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "answer text"})
	waitFor(t, "insert result", 8*time.Second, func() bool {
		return col.ctlOfType("insert_result") != nil
	})
	m := col.ctlOfType("insert_result")
	if m["outcome"] != "denied" {
		t.Fatalf("outcome = %v context %v — a generic '?' line is not composer evidence",
			m["outcome"], m["context"])
	}
	if fmt.Sprint(m["context"]) == "agent_composer" {
		t.Fatalf("generic-tier freetext match classified as agent_composer — escalation provenance broken")
	}
	if m["reason"] != "foreground_not_shell" {
		t.Fatalf("reason = %v, want the base denial foreground_not_shell", m["reason"])
	}
}
