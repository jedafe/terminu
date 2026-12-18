// Ref: §15 — "central segments browser input into sequenced input frames
// within the host's chunk cap." Regression: a browser paste larger than
// TU_NODE_STREAM_CHUNK_KB (default 16 KiB) previously crossed the wire
// as one oversized binary frame, which the host rejects as a
// connection-fatal protocol error — a routine paste killed the
// control↔host incarnation and lost the input. The segmentation must
// reassemble byte-exactly: input positions are ordered send-truth and
// the PTY sees one contiguous byte stream.
package e2e

import (
	"strings"
	"testing"
	"time"
)

func TestLargePasteSegmentsAndAppliesExactly(t *testing.T) {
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

	// ~29 KiB in one browser write — nearly double the default 16 KiB
	// host chunk cap, so exact application is impossible unless central
	// segmented the paste into ordered in-cap frames. The end marker
	// proves the tail arrived unmangled: any dropped or reordered chunk
	// breaks the contiguous echo string.
	body := "START" + strings.Repeat("x", 30000) + "END"
	writeInput(t, ws, "echo "+body+"\n")
	waitFor(t, "exact large-paste echo", 20*time.Second, func() bool {
		return col.contains(body)
	})

	// the channel never died — the session still answers afterward
	writeInput(t, ws, "echo survived\n")
	waitFor(t, "post-paste echo", 10*time.Second, func() bool { return col.contains("survived") })
}
