// Ref: §15 — input positions inside an epoch are hole-free ordered
// send-truth. The pre-fix forwarding path assigned positions, persisted,
// and wrote in separate steps with no cross-goroutine ordering: two
// attached tabs forwarding concurrently could invert write order (the
// node rejects out-of-order positions as protocol errors — channel
// death) or rewind positions another goroutine already consumed
// (duplicate positions — same). This test hammers concurrent multi-tab
// forwarding and demands exact application: every byte sequence echoed,
// channel alive throughout.
package e2e

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestConcurrentInputForwardingExactOrder(t *testing.T) {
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

	// four attached tabs — the realistic concurrent-forwarding topology
	const tabs = 4
	const perTab = 15
	var wss []*websocket.Conn
	var cols []*collector
	for i := 0; i < tabs; i++ {
		ws, err := central.attachSession(sessID)
		if err != nil {
			t.Fatalf("attach tab %d: %v", i, err)
		}
		defer ws.CloseNow()
		wss = append(wss, ws)
		cols = append(cols, startCollector(ws))
	}
	// warm the path
	writeInput(t, wss[0], "echo warm\n")
	waitFor(t, "warm echo", 10*time.Second, func() bool { return cols[0].contains("warm") })

	// all tabs hammer concurrently — every input a distinct echo marker
	var wg sync.WaitGroup
	for g := 0; g < tabs; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < perTab; i++ {
				writeInput(t, wss[g], fmt.Sprintf("echo m%d-%d\n", g, i))
			}
		}(g)
	}
	wg.Wait()

	// exact application truth: every marker from every tab must echo.
	// Reordering or duplication inside the epoch is a channel-fatal
	// protocol error — survival alone is half the proof; full echo is
	// the other half.
	for g := 0; g < tabs; g++ {
		for i := 0; i < perTab; i++ {
			marker := fmt.Sprintf("m%d-%d", g, i)
			waitFor(t, "marker "+marker, 15*time.Second, func() bool {
				return cols[0].contains(marker)
			})
		}
	}
	// the channel never died — the session still answers afterward
	writeInput(t, wss[0], "echo survived\n")
	waitFor(t, "post-hammer echo", 10*time.Second, func() bool { return cols[0].contains("survived") })
}
