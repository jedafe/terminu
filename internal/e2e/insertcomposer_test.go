//go:build linux

// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2+A8 — the node
// composer end-to-end proof: a raw-mode non-shell composer-shaped process
// denies the base classes, control escalates because detection is its
// plane, and the invocation resolves to agent_composer only when the
// whole chain is present — curated adapter binding by real foreground,
// licensed target-correct pin verification, and a fresh scan whose
// evaluation sees the freetext waiting state. Every hop is the real one.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeDevinSrc is a stdlib-only composer simulation: raw-mode echo-off
// line discipline (so NO base class applies — the composer escalation is
// the only positive path), a bare `>` input row with the cursor parked
// on it, and a --version answer satisfying the devin pin constraint.
const fakeDevinSrc = `package main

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
	// composer line discipline: ICANON and ECHO both clear — the shape
	// that makes every structural class honestly inapplicable
	var t syscall.Termios
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5401, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	t.Lflag &^= 0xA // ICANON|ECHO
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5402, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	fmt.Print("Composing a session.\r\n\r\n>")
	// a bare select{} trips the runtime's deadlock detector — sleep
	// carries a timer and idles exactly as a waiting composer does
	for {
		time.Sleep(time.Hour)
	}
}
`

func buildFakeDevin(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	srcPath := tmp + "/main.go"
	if err := os.WriteFile(srcPath, []byte(fakeDevinSrc), 0o644); err != nil {
		t.Fatalf("write fake devin: %v", err)
	}
	exePath := tmp + "/devin"
	cmd := exec.Command("go", "build", "-o", exePath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake devin: %v — %s", err, out)
	}
	return exePath
}

// agentsPinStatus reads the /api/agents projection for one session —
// the operator-surface truth of binding and pin verification.
func agentsPinStatus(t *testing.T, central *centralRig, sessID string) (tool, pin string, ok bool) {
	t.Helper()
	req, err := http.NewRequest("GET", central.srv.URL+"/api/agents", nil)
	if err != nil {
		return "", "", false
	}
	req.Header.Set("Cookie", central.cookie)
	res, err := central.srv.Client().Do(req)
	if err != nil || res.StatusCode != 200 {
		return "", "", false
	}
	defer res.Body.Close()
	var env struct {
		Data []map[string]any `json:"data"`
	}
	if json.NewDecoder(res.Body).Decode(&env) != nil {
		return "", "", false
	}
	for _, ag := range env.Data {
		sess, _ := ag["session"].(map[string]any)
		if sess["id"] == sessID {
			tool, _ := ag["tool"].(string)
			pin, _ := ag["pin_status"].(string)
			return tool, pin, true
		}
	}
	return "", "", false
}

func TestInsertNodeAgentComposer(t *testing.T) {
	exePath := buildFakeDevin(t)
	central, sessID := spawnNodeInsertRig(t, "/bin/sh")
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	// exec-replace into the composer — real operator flow, the binary
	// becomes the foreground by the kernel's own truth
	if err := ws.Write(context.Background(), websocket.MessageBinary,
		[]byte("exec "+exePath+"\n")); err != nil {
		t.Fatalf("exec write: %v", err)
	}

	// the whole verification prelude must land first: adapter binding,
	// probe licensing, probe execution, pin verified. The /api/agents
	// projection is the operator-surface truth of exactly that chain.
	deadline := time.Now().Add(20 * time.Second)
	var lastTool, lastPin string
	var lastOK bool
	for time.Now().Before(deadline) {
		lastTool, lastPin, lastOK = agentsPinStatus(t, central, sessID)
		if lastOK && lastTool == "devin" && lastPin == "verified" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !(lastOK && lastTool == "devin" && lastPin == "verified") {
		rows, _ := central.q.ListAudit(context.Background(), 80)
		var probeRows []string
		for _, r := range rows {
			if r.Action == "node.adapter_pin_probe" {
				probeRows = append(probeRows, r.Result+"@"+r.Target)
			}
		}
		code, sessOut := central.do("GET", "/api/sessions/"+sessID, "")
		t.Fatalf("pin never verified — tool=%q pin=%q ok=%v probe-audit=%v session(%d)=%v",
			lastTool, lastPin, lastOK, probeRows, code, sessOut)
	}

	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "composer text"})
	waitFor(t, "insert result", 8*time.Second, func() bool {
		return col.ctlOfType("insert_result") != nil
	})
	grant := col.ctlOfType("insert_result")
	if grant["outcome"] != "applied" {
		t.Fatalf("outcome = %v reason %v, want applied/agent_composer", grant["outcome"], grant["reason"])
	}
	if grant["context"] != "agent_composer" {
		t.Fatalf("context = %v, want agent_composer — the escalation positive", grant["context"])
	}
}

// The gate proof: identical composer shape but the pin never verifies —
// the version is outside the constraint — and the invocation must deny.
// Positive evidence is a chain: every link or nothing.
func TestInsertNodeComposerUnverifiedPinDenies(t *testing.T) {
	tmp := t.TempDir()
	badSrc := `package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("devin 2999.0.0")
		return
	}
	var t syscall.Termios
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5401, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	t.Lflag &^= 0xA
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5402, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	fmt.Print("Composing a session.\r\n\r\n>")
	// a bare select{} trips the runtime's deadlock detector — sleep
	// carries a timer and idles exactly as a waiting composer does
	for {
		time.Sleep(time.Hour)
	}
}
`
	if err := os.WriteFile(tmp+"/main.go", []byte(badSrc), 0o644); err != nil {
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

	// binding lands but verification never satisfies — wait long enough
	// for the probe flow to have run its course honestly
	waitFor(t, "adapter bound in the agents projection", 20*time.Second, func() bool {
		tool, _, ok := agentsPinStatus(t, central, sessID)
		return ok && tool == "devin"
	})
	time.Sleep(3 * time.Second)

	sendCtlFrame(t, ws, map[string]any{"type": "insert_text", "payload": "composer text"})
	waitFor(t, "insert result", 8*time.Second, func() bool {
		return col.ctlOfType("insert_result") != nil
	})
	m := col.ctlOfType("insert_result")
	if m["outcome"] != "denied" {
		t.Fatalf("outcome = %v context %v, want denied — an unverified pin is not evidence",
			m["outcome"], m["context"])
	}
	if fmt.Sprint(m["context"]) == "agent_composer" {
		t.Fatalf("composer class without pin verification — the chain is broken")
	}
}
