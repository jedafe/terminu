//go:build linux

package e2e

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The core 7.05 proof: enrollment exchange → machine channel → spawn →
// output truth → input application → exit truth, all through the real
// protocol machinery end to end.
func TestEnrollConnectSpawnInputOutput(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)

	// channel activation is asynchronous — wait for central reachability
	waitFor(t, "node channel online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// operator spawn through the REST surface — the asynchronous durable
	// path: starting row + op identity, never pretend-local truth
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 201 {
		t.Fatalf("spawn: status %d — %v", code, out)
	}
	sessObj, _ := out["session"].(map[string]any)
	sessID, _ := sessObj["id"].(string)
	if sessID == "" {
		t.Fatalf("spawn response missing session id: %v", out)
	}
	opID, _ := out["op_id"].(string)
	if opID == "" {
		t.Fatalf("spawn response missing op_id: %v", out)
	}

	// spawn truth arrives over the machine channel — the row leaves
	// starting with generation evidence incorporated
	waitFor(t, "session working", 10*time.Second, func() bool {
		code, out := central.do("GET", "/api/sessions/"+sessID, "")
		if code != 200 {
			return false
		}
		st, _ := out["state"].(string)
		return st == "working"
	})

	// op truth: the spawn operation closes succeeded
	waitFor(t, "spawn op succeeded", 5*time.Second, func() bool {
		op, err := central.q.GetNodeOp(context.Background(), opID)
		return err == nil && op.State == "succeeded"
	})

	// output truth: write to the PTY through the browser socket path and
	// read the echo back through the mirror — input AND output in one
	// round trip. The browser surface is the operator's actual path.
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()

	// replayed data frames legitimately precede hello — read until the
	// control frame arrives; it carries the required stream_instance
	var hello map[string]any
	for i := 0; i < 32; i++ {
		m := readCtlOrData(t, ws)
		if hello2, ok := m["type"].(string); ok && hello2 == "hello" {
			hello = m
			break
		}
	}
	if hello == nil {
		t.Fatal("hello never arrived")
	}
	inst, _ := hello["stream_instance"].(string)
	if inst == "" {
		t.Fatalf("hello missing stream_instance: %v", hello)
	}

	// input: keystrokes flow epoch/seq-stamped through the machine
	// channel to the real PTY
	if err := ws.Write(context.Background(), websocket.MessageBinary, []byte("echo e2e-$((40+2))\n")); err != nil {
		t.Fatalf("input write: %v", err)
	}

	// output: the echo returns through node ring → machine channel →
	// central mirror → browser socket — the full data plane
	got := readUntilContains(t, ws, "e2e-42", 10*time.Second)
	if !got {
		t.Fatal("echo output never arrived through the mirror")
	}

	// exit truth: terminate the shell, the row transitions terminal
	if err := ws.Write(context.Background(), websocket.MessageBinary, []byte("exit 7\n")); err != nil {
		t.Fatalf("exit write: %v", err)
	}
	waitFor(t, "session terminal", 10*time.Second, func() bool {
		code, out := central.do("GET", "/api/sessions/"+sessID, "")
		if code != 200 {
			return false
		}
		st, _ := out["state"].(string)
		return st == "done" || st == "error" || st == "ended"
	})
}

// spawn rejection truth: offline node refuses spawn point-in-time.
func TestSpawnOfflineNodeRejected(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	waitFor(t, "node online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})
	// kill the node — reachability degrades; spawn must refuse
	node.cancel()
	waitFor(t, "node offline", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 502 {
		t.Fatalf("offline spawn should be 502, got %d — %v", code, out)
	}
	e2, _ := out["error"].(map[string]any)
	if e2["code"] != "node_unreachable" {
		t.Fatalf("error code: %v", out)
	}
}

// termination queueing: offline terminate is durable queued intent with
// op identity — never claimed dead.
func TestTerminateOfflineQueues(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	waitFor(t, "node online", 10*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, node.nodeID))
	if code != 201 {
		t.Fatalf("spawn: %d — %v", code, out)
	}
	sessObj, _ := out["session"].(map[string]any)
	sessID, _ := sessObj["id"].(string)
	waitFor(t, "session working", 10*time.Second, func() bool {
		c, o := central.do("GET", "/api/sessions/"+sessID, "")
		st, _ := o["state"].(string)
		return c == 200 && st == "working"
	})

	// drop the node, then terminate — queued, never claimed
	node.cancel()
	waitFor(t, "node offline", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})
	code, out = central.do("DELETE", "/api/sessions/"+sessID, "")
	if code != 200 {
		t.Fatalf("terminate: %d — %v", code, out)
	}
	if out["status"] != "queued" {
		t.Fatalf("offline terminate should queue, got %v", out)
	}
	opID, _ := out["op_id"].(string)
	if opID == "" {
		t.Fatalf("queued terminate missing op_id: %v", out)
	}
}

// --- browser socket test helpers ---

func (r *centralRig) attachSession(sessID string, lastSeq uint64, instance string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL(r.srv.URL, "/ws/session/"+sessID), &websocket.DialOptions{
		HTTPClient: r.srv.Client(),
		HTTPHeader: http_CookieHeader(r.cookie),
	})
	if err != nil {
		return nil, err
	}
	attach := map[string]any{"type": "attach", "last_seq": lastSeq}
	if instance != "" {
		attach["stream_instance"] = instance
	}
	buf, _ := json.Marshal(attach)
	if err := ws.Write(ctx, websocket.MessageText, buf); err != nil {
		ws.CloseNow()
		return nil, err
	}
	return ws, nil
}

// readCtlOrData reads one frame — data frames decode as {"type":"data"}
// sentinels so the attach replay ordering can be tolerated generically.
func readCtlOrData(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mt, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	if mt != websocket.MessageText {
		return map[string]any{"type": "data"}
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("frame not JSON: %s", data)
	}
	return m
}

func readCtl(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mt, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	if mt != websocket.MessageText {
		t.Fatalf("expected text frame, got binary %d bytes", len(data))
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("frame not JSON: %s", data)
	}
	return m
}

// readUntilContains collects output payloads until the needle appears —
// data frames carry the 8-byte seq prefix the resync contract fixes.
func readUntilContains(t *testing.T, ws *websocket.Conn, needle string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var acc []byte
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Until(deadline))
		mt, data, err := ws.Read(ctx)
		cancel()
		if err != nil {
			t.Logf("readUntilContains(%q): read error: %v", needle, err)
			return false
		}
		if mt == websocket.MessageBinary && len(data) > 8 {
			_ = binary.BigEndian.Uint64(data[:8])
			acc = append(acc, data[8:]...)
			if strings.Contains(string(acc), needle) {
				return true
			}
		}
	}
	return false
}
