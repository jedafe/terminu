// Ref: .teos/sections/15-remote-node-daemon.md (Node-local detection)
// End-to-end validation of the 7.06 detection pipeline: host trigger gate
// → correlated gate_event+snapshot → control reconstruction/evaluation →
// machine detection frame → central projection. Nothing is mocked — the
// real PTY, real /proc binding, real machine channel.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestDetectionConfirmPrompt proves the whole chain: output quiescence
// gates a scan, the host emits correlated evidence, control reconstructs
// and evaluates the generic tiers, and central projects the detected
// state durably and onto the session socket.
func TestDetectionConfirmPrompt(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)

	waitFor(t, "node channel online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 201 {
		t.Fatalf("spawn: status %d — %v", code, out)
	}
	sessObj, _ := out["session"].(map[string]any)
	sessID, _ := sessObj["id"].(string)

	waitFor(t, "session working", 10*time.Second, func() bool {
		code, out := central.do("GET", "/api/sessions/"+sessID, "")
		if code != 200 {
			return false
		}
		st, _ := out["state"].(string)
		return st == "working"
	})

	// attach + input: a y/n confirm prompt is the G1 generic detection
	// oracle — deterministic content, exact trigger-gate timing
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()

	if err := ws.Write(context.Background(), websocket.MessageBinary,
		[]byte("printf 'Delete? [y/N] '; read x\n")); err != nil {
		t.Fatalf("input write: %v", err)
	}

	// the durable projection: detection crosses evaluation → machine
	// frame → central state write. Quiescence is ~400ms plus channel
	// latency — generous bound for loaded CI.
	waitFor(t, "waiting-for-input projected", 15*time.Second, func() bool {
		code, out := central.do("GET", "/api/sessions/"+sessID, "")
		if code != 200 {
			return false
		}
		st, _ := out["state"].(string)
		return st == "waiting-for-input"
	})
}

// TestDetectionProbeLicensing proves the licensed-probe state machine: a
// curated adapter binds by foreground truth, node-control requests a
// probe license for the exact target executable, central validates and
// permits (audited under the machine principal), the probe executes
// locally with structured argv, and the resulting target-correct pin
// status rides detection metadata — never central's local pin table.
func TestDetectionProbeLicensing(t *testing.T) {
	// a minimal fake curated CLI: prints a version for --version, idles
	// otherwise. Compiled to a temp bin as `claude` — the adapter binds
	// on the exact process name.
	tmp := t.TempDir()
	src := `package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "version") {
		fmt.Println("claude 2.1.0")
		return
	}
	time.Sleep(10 * time.Minute)
}
`
	srcPath := tmp + "/main.go"
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatalf("write fake cli: %v", err)
	}
	exePath := tmp + "/claude"
	cmd := exec.Command("go", "build", "-o", exePath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake cli: %v — %s", err, out)
	}

	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)

	waitFor(t, "node channel online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// shell spawn, then exec-replace into the fake CLI — the binary
	// becomes the foreground process by real operator flow (direct argv
	// spawns are launch-profile territory, not the public route)
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 201 {
		t.Fatalf("spawn: status %d — %v", code, out)
	}
	sessObj, _ := out["session"].(map[string]any)
	sessID, _ := sessObj["id"].(string)

	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	if err := ws.Write(context.Background(), websocket.MessageBinary,
		[]byte("exec "+exePath+"\n")); err != nil {
		t.Fatalf("exec write: %v", err)
	}

	// the licensing decision is audited under the machine principal —
	// permit proves shape validation passed and the license issued
	// the audit target is the probe executable itself — the proc-exe of
	// the measured process: the kernel-inode-direct form is exactly what
	// was licensed, and the path shape proves no readlink stand-in or
	// PATH resolution snuck back into the measurement
	waitFor(t, "probe license audited", 15*time.Second, func() bool {
		rows, err := central.q.ListAudit(context.Background(), 50)
		if err != nil {
			return false
		}
		for _, r := range rows {
			if r.Action == "node.adapter_pin_probe" && r.Result == "permit" &&
				strings.HasPrefix(r.Target, "/proc/") && strings.HasSuffix(r.Target, "/exe") {
				return true
			}
		}
		return false
	})

	// adapter binding reaches the operator surface: the session shows
	// the curated tool through /api/agents (envelope-wrapped per the
	// api-response-format contract)
	waitFor(t, "agent bound with tool", 10*time.Second, func() bool {
		req, err := http.NewRequest("GET", central.srv.URL+"/api/agents", nil)
		if err != nil {
			return false
		}
		req.Header.Set("Cookie", central.cookie)
		res, err := central.srv.Client().Do(req)
		if err != nil || res.StatusCode != 200 {
			return false
		}
		defer res.Body.Close()
		var env struct {
			Data []map[string]any `json:"data"`
		}
		if json.NewDecoder(res.Body).Decode(&env) != nil {
			return false
		}
		agents := env.Data
		for _, ag := range agents {
			sess, _ := ag["session"].(map[string]any)
			if sess["id"] == sessID && ag["tool"] == "claude" {
				return true
			}
		}
		if os.Getenv("E2E_DEBUG") != "" {
			b, _ := json.Marshal(agents)
			t.Logf("agents response: %s", b)
		}
		return false
	})
}

// TestDetectionConvergesAcrossPartition proves the mandatory post-
// reconciliation refresh: a state transition that happens while the
// machine channel is down cannot be observed centrally in real time, so
// the refresh after reconnect is the only convergence path. The oracle
// is a self-answering timed prompt — waiting truth partitions in,
// working truth must converge out.
func TestDetectionConvergesAcrossPartition(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)

	waitFor(t, "node channel online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 201 {
		t.Fatalf("spawn: status %d — %v", code, out)
	}
	sessID := out["session"].(map[string]any)["id"].(string)
	waitFor(t, "session working", 10*time.Second, func() bool {
		c, o := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := o["state"].(string)
		return c == 200 && st == "working"
	})

	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()
	col := startCollector(ws)

	// timed prompt: waiting truth now, auto-answering in ~4s — a delayed
	// pipe rather than `read -t` (dash has no -t); the prompt renders on
	// the terminal exactly as an interactive read would
	writeInput(t, ws, "( sleep 4; printf 'y\\n' ) | { printf 'Delete? [y/N] '; read x; }\n")
	waitFor(t, "waiting-for-input projected", 15*time.Second, func() bool {
		c, o := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := o["state"].(string)
		return c == 200 && st == "waiting-for-input"
	})

	// partition — the read times out while the channel is down, so the
	// waiting→working transition is unobservable in real time
	central.nodes.RevokeChannelForTest(node.nodeID)
	waitFor(t, "channel dropped", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})
	time.Sleep(4500 * time.Millisecond) // the delayed pipe answers partitioned

	waitFor(t, "channel restored", 15*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// the mandatory refresh must converge central truth back to working
	// — without it the row would sit in a stale wait forever
	waitFor(t, "working reconverged", 15*time.Second, func() bool {
		c, o := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := o["state"].(string)
		return c == 200 && st == "working"
	})
	_ = col // socket loss semantics covered elsewhere
}
