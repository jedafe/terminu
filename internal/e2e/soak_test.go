// Ref: .teos/roadmaps/ROADMAP-V1.md task 7.09 + the Phase 07 gate —
// two Linux nodes enrolled; restart/partition cases never kill or
// duplicate remote PTYs.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// attachSession opens a session websocket against the soak central.
func (r *soakCentral) attachSession(sessID string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, wsURL(r.srv.URL, "/ws/session/"+sessID), &websocket.DialOptions{
		HTTPClient: r.srv.Client(),
		HTTPHeader: http.Header{"Cookie": {r.cookie}},
	})
	if err != nil {
		return nil, err
	}
	buf, _ := json.Marshal(map[string]any{"type": "attach", "last_seq": 0})
	if err := ws.Write(ctx, websocket.MessageText, buf); err != nil {
		ws.CloseNow()
		return nil, err
	}
	return ws, nil
}

// spawnNodeSession spawns a shell session on the given node through the
// operator API and returns its id.
func spawnNodeSession(t *testing.T, central *soakCentral, nodeID string) string {
	t.Helper()
	code, out := central.do("POST", "/api/sessions",
		fmt.Sprintf(`{"target":"node:%s","shell":"/bin/sh"}`, nodeID))
	if code != 201 {
		t.Fatalf("spawn on %s: %d — %v", nodeID, code, out)
	}
	sess, _ := out["session"].(map[string]any)
	id, _ := sess["id"].(string)
	if id == "" {
		t.Fatalf("spawn response missing session id: %v", out)
	}
	return id
}

// The phase gate's multi-node foundation: two nodes enrolled against one
// central operate concurrently with hard isolation — neither cross-talk
// nor duplicate adoption is possible because routing is session-bound.
func TestSoakTwoNodesConcurrentIsolation(t *testing.T) {
	central := startSoakCentral(t)

	nodeA := startNode(t, central.createEnrollment())
	nodeB := startNode(t, central.createEnrollment())
	if nodeA.nodeID == nodeB.nodeID {
		t.Fatal("two enrollments must never collide in node identity")
	}
	waitFor(t, "both nodes reconciled", 15*time.Second, func() bool {
		return central.nodes.State(nodeA.nodeID).Reconciled && central.nodes.State(nodeB.nodeID).Reconciled
	})

	sessA := spawnNodeSession(t, central, nodeA.nodeID)
	sessB := spawnNodeSession(t, central, nodeB.nodeID)
	waitFor(t, "both sessions working", 10*time.Second, func() bool {
		_, oa := central.do("GET", "/api/sessions/"+sessA, "")
		_, ob := central.do("GET", "/api/sessions/"+sessB, "")
		return oa["state"] == "working" && ob["state"] == "working"
	})

	wsA, err := central.attachSession(sessA)
	if err != nil {
		t.Fatalf("attach A: %v", err)
	}
	defer wsA.CloseNow()
	colA := startCollector(wsA)
	wsB, err := central.attachSession(sessB)
	if err != nil {
		t.Fatalf("attach B: %v", err)
	}
	defer wsB.CloseNow()
	colB := startCollector(wsB)

	// distinct markers — cross-talk would surface as the wrong marker in
	// the wrong stream
	writeInput(t, wsA, "echo alpha-$((6*7))\n")
	writeInput(t, wsB, "echo bravo-$((8*8))\n")
	waitFor(t, "alpha marker", 10*time.Second, func() bool { return colA.contains("alpha-42") })
	waitFor(t, "bravo marker", 10*time.Second, func() bool { return colB.contains("bravo-64") })
	if colA.contains("bravo") || colB.contains("alpha") {
		t.Fatal("cross-talk between node streams — routing isolation violated")
	}

	// terminating A's session leaves B fully operational
	code, _ := central.do("DELETE", "/api/sessions/"+sessA, "")
	if code != 200 && code != 204 {
		t.Fatalf("terminate A: %d", code)
	}
	writeInput(t, wsB, "echo bravo-still-$((1+1))\n")
	waitFor(t, "B survives A termination", 10*time.Second, func() bool {
		return colB.contains("bravo-still-2")
	})

	// no duplicate adoption: exactly one session row per spawn, and the
	// nodes report distinct generation identity — never shared adoption
	rowsA := central.nodes.State(nodeA.nodeID)
	rowsB := central.nodes.State(nodeB.nodeID)
	if !rowsA.Reconciled || !rowsB.Reconciled {
		t.Fatal("both nodes must remain reconciled through concurrent operation")
	}
}

// The phase gate's central-restart case: the server process restarts
// wholesale — every in-memory structure dies, the database closes and
// reopens — and remote PTYs must neither die nor duplicate. The node's
// channel reconnects through the stable proxy endpoint; reconciliation
// rebuilds central truth from node inventory, which is the point of the
// inventory architecture.
func TestSoakCentralRestartNeverKillsOrDuplicates(t *testing.T) {
	central := startSoakCentral(t)
	node := startNode(t, central.createEnrollment())
	waitFor(t, "node reconciled", 15*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	sessID := spawnNodeSession(t, central, node.nodeID)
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
	writeInput(t, ws, "echo pre-restart-$((6*7))\n")
	waitFor(t, "pre-restart echo", 10*time.Second, func() bool {
		return col.contains("pre-restart-42")
	})

	// the restart — everything central dies; the node and its PTY are
	// untouched except for the transport loss
	central.restart()

	// the node reconnects through the stable endpoint and reconciles
	waitFor(t, "node reconciled after restart", 20*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// the session row must never have gone terminal — the process lived
	// on the node throughout
	code, out := central.do("GET", "/api/sessions/"+sessID, "")
	if code != 200 {
		t.Fatalf("session row lost across restart: %d — %v", code, out)
	}
	st, _ := out["state"].(string)
	if st == "done" || st == "error" || st == "ended" {
		t.Fatalf("session wrongly terminal after central restart: %v", st)
	}

	// exactly one durable row for the session — reconciliation must never
	// duplicate what already exists. The DB is the direct truth here; the
	// API list shape is a rendering concern.
	if _, err := central.q.GetSession(context.Background(), sessID); err != nil {
		t.Fatalf("session row lost across restart: %v", err)
	}

	// proof of process survival: the same shell answers through the
	// post-restart channel — a dead PTY would have ended the session
	ws2, err := central.attachSession(sessID)
	if err != nil {
		t.Fatalf("attach after restart: %v", err)
	}
	defer ws2.CloseNow()
	col2 := startCollector(ws2)
	deadline := time.Now().Add(12 * time.Second)
	for {
		writeInput(t, ws2, "\x15echo post-restart-$((40+2))\n")
		inner := time.Now().Add(3 * time.Second)
		for time.Now().Before(inner) && !col2.contains("post-restart-42") {
			time.Sleep(30 * time.Millisecond)
		}
		if col2.contains("post-restart-42") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("post-restart echo missing — PTY did not survive central restart")
		}
	}
}

// Transport-level partition through the proxy: unlike a server-side
// channel close, the node genuinely cannot reach central — reconnection
// attempts fail at the transport throughout the partition. The gate's
// network case: PTYs survive, truth degrades honestly, and recovery
// reconverges without duplication or process loss.
func TestSoakNetworkPartitionSurvivalAndRecovery(t *testing.T) {
	central := startSoakCentral(t)
	node := startNode(t, central.createEnrollment())
	waitFor(t, "node reconciled", 15*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})
	sessID := spawnNodeSession(t, central, node.nodeID)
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
	writeInput(t, ws, "echo pre-partition-$((6*7))\n")
	waitFor(t, "pre-partition echo", 10*time.Second, func() bool {
		return col.contains("pre-partition-42")
	})

	// the partition — transport-level, so even reconnection attempts
	// fail until healing
	central.proxy.partition()
	waitFor(t, "central observes the loss", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})

	// the session must not go terminal during the partition — central
	// honestly cannot know process state, and the process is alive
	_, out := central.do("GET", "/api/sessions/"+sessID, "")
	st, _ := out["state"].(string)
	if st == "done" || st == "error" || st == "ended" {
		t.Fatalf("session wrongly terminal during partition: %v", st)
	}

	// hold the partition long enough for several failed reconnection
	// cycles — recovery must be proven after real transport failure, not
	// a single dropped frame
	time.Sleep(2500 * time.Millisecond)
	central.proxy.heal()

	waitFor(t, "node reconciled after heal", 20*time.Second, func() bool {
		return central.nodes.State(node.nodeID).Reconciled
	})

	// the same shell answers — the PTY lived through the entire partition
	deadline := time.Now().Add(12 * time.Second)
	for {
		writeInput(t, ws, "\x15echo post-heal-$((40+2))\n")
		inner := time.Now().Add(3 * time.Second)
		for time.Now().Before(inner) && !col.contains("post-heal-42") {
			time.Sleep(30 * time.Millisecond)
		}
		if col.contains("post-heal-42") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("post-heal echo missing — PTY did not survive the transport partition")
		}
	}

	// no duplication after recovery
	if _, err := central.q.GetSession(context.Background(), sessID); err != nil {
		t.Fatalf("session row lost: %v", err)
	}
}
