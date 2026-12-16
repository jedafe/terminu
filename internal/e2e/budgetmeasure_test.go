// Ref: .teos/roadmaps/ROADMAP-V1.md task 7.09 — budgets documented.
// These are measurement tests: they produce the latency numbers the
// phase gate requires, against the real machine channel end to end.
// Methodology honesty: loopback transport is the LAN best case — the
// <50 ms input budget is a LAN figure, so loopback is the right
// measurement floor; wide-area latency is transport, not implementation.
package e2e

import (
	"context"
	"fmt"
	"github.com/coder/websocket"
	"testing"
	"time"
)

// Input-to-output round trip through the real path: browser ws input →
// central → machine channel → node relay → host → PTY → shell echo back
// out the same chain. The <50 ms LAN budget applies to this whole loop.
func TestBudgetInputRoundTripLatency(t *testing.T) {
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
	// warm the path — first echo includes shell setup noise
	writeInput(t, ws, "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return col.contains("warm") })

	const samples = 20
	var total time.Duration
	var worst time.Duration
	for i := 0; i < samples; i++ {
		marker := fmt.Sprintf("rtt-%d-$((2+2))", i)
		want := fmt.Sprintf("rtt-%d-4", i)
		start := time.Now()
		writeInput(t, ws, "echo "+marker+"\n")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !col.contains(want) {
			time.Sleep(time.Millisecond)
		}
		if !col.contains(want) {
			t.Fatalf("sample %d never echoed", i)
		}
		el := time.Since(start)
		total += el
		if el > worst {
			worst = el
		}
	}
	avg := total / samples
	t.Logf("BUDGET input round-trip: avg=%v worst=%v samples=%d", avg, worst, samples)
	if avg > 50*time.Millisecond {
		t.Fatalf("input round-trip avg %v exceeds the 50ms LAN budget", avg)
	}
}

// Reconnect resync: partition-to-first-input round trip after healing.
// The <3 s budget covers reconnection, re-authentication, reconciliation,
// and the input path reopening — the whole operator-visible truth.
func TestBudgetReconnectResyncLatency(t *testing.T) {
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
	writeInput(t, ws, "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return col.contains("warm") })

	// partition, hold briefly, then heal — the heal timestamp is the
	// measurement start
	central.proxy.partition()
	waitFor(t, "central observes loss", 10*time.Second, func() bool {
		return !central.nodes.State(node.nodeID).Online
	})
	time.Sleep(500 * time.Millisecond)

	start := time.Now()
	central.proxy.heal()
	// resync is complete when input typed now round-trips — that covers
	// reconnection, reconciliation, and the relay path reopening
	deadline := time.Now().Add(15 * time.Second)
	resynced := time.Duration(0)
	for time.Now().Before(deadline) {
		writeInput(t, ws, "\x15echo resync-$((40+2))\n")
		inner := time.Now().Add(2 * time.Second)
		for time.Now().Before(inner) && !col.contains("resync-42") {
			time.Sleep(30 * time.Millisecond)
		}
		if col.contains("resync-42") {
			resynced = time.Since(start)
			break
		}
	}
	if resynced == 0 {
		t.Fatal("resync never completed")
	}
	t.Logf("BUDGET reconnect resync: %v (heal→input round-trip)", resynced)
	if resynced > 3*time.Second {
		t.Fatalf("resync %v exceeds the 3s budget", resynced)
	}
}

// Detection latency — the gate's "measurably beats the Phase-06 SSH
// baseline" comparison. The node-local path is event-driven: quiescence
// detection → machine frame → central projection. The SSH baseline is
// structurally bounded below by the scrape probe cadence — a poll
// interval measured in seconds, because scraping is a remote shell-out
// whose cost is per-probe. This measurement produces the node-local
// number; the comparison documentation lives in the phase-close doc.
func TestBudgetDetectionLatency(t *testing.T) {
	central := startCentral(t)
	bundle := central.createEnrollment()
	node := startNode(t, bundle)
	// dispatch-readiness is reconciliation, never mere authentication —
	// operations lawfully refuse on an unreconciled channel, so measuring
	// anything through a spawn requires the durable-truth round trip
	waitFor(t, "node channel reconciled", 10*time.Second, func() bool {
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
		_, o := central.do("GET", "/api/sessions/"+sessID, "")
		return o["state"] == "working"
	})
	ws, err := central.attachSession(sessID, 0, "")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer ws.CloseNow()

	start := time.Now()
	if err := ws.Write(context.Background(), websocket.MessageBinary,
		[]byte("printf 'Delete? [y/N] '; read x\n")); err != nil {
		t.Fatalf("input write: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, o := central.do("GET", "/api/sessions/"+sessID, "")
		if o["state"] == "waiting-for-input" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	el := time.Since(start)
	_, o := central.do("GET", "/api/sessions/"+sessID, "")
	if o["state"] != "waiting-for-input" {
		t.Fatal("wait state never projected")
	}
	t.Logf("BUDGET detection latency: %v (input-write → central projection; harness quiescence 80ms)", el)
	// the node-local number must beat the scrape-cadence floor — even a
	// 1s probe interval means multi-second detection latency in the SSH
	// baseline; the gate requires measurable improvement
	if el > 2*time.Second {
		t.Fatalf("detection latency %v — no measurable improvement over scrape cadence", el)
	}
}
