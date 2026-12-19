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

	// The observation oracle is a raw-mode cat, deliberately: the byte
	// exactness being proven is the pipeline's — segmentation, ordering,
	// reassembly — and a canonical line discipline corrupts that oracle
	// before the pipeline's truth can reach the screen. The kernel caps
	// canonical input lines at 4096 bytes and discards the excess, so a
	// 29 KiB paste typed at an interactive dash prompt can never survive
	// contiguously; whether the kernel's own input echo accidentally
	// contains the full run is a timing race that has nothing to do with
	// what the pipeline delivered (this test flaked both directions on
	// exactly that artifact). With ICANON off, cat copies the input byte
	// stream verbatim — what arrives is exactly what central wrote.
	// The mode change needs a true execution barrier: bytes written before
	// stty runs are still canonical-echoed by the kernel, so a plain
	// sentinel cannot distinguish "cat is copying" from "the kernel echoed
	// the type-ahead". The sentinel is therefore split with shell quoting
	// — the typed line never contains it, so its appearance is exclusively
	// the echo command's output, which sequential execution places strictly
	// after the stty. Once ICANON is off the input byte stream is exact
	// regardless of when cat starts reading, so no second barrier exists.
	writeInput(t, ws, "stty -icanon -echo; echo STTYDON\"\"E991\n")
	waitFor(t, "raw mode applied", 10*time.Second, func() bool { return col.contains("STTYDONE991") })
	writeInput(t, ws, "cat\n")

	// ~29 KiB in one browser write — nearly double the default 16 KiB
	// host chunk cap, so exact application is impossible unless central
	// segmented the paste into ordered in-cap frames. The end marker
	// proves the tail arrived unmangled: any dropped or reordered chunk
	// breaks the contiguous echo string.
	body := "START" + strings.Repeat("x", 30000) + "END"
	writeInput(t, ws, body+"\n")
	waitFor(t, "exact large-paste echo", 20*time.Second, func() bool {
		return col.contains(body)
	})

	// the channel never died — the session still answers afterward.
	// SIGINT ends cat; the settle window covers signal delivery before
	// the next command bytes, which cat would otherwise still be eating.
	writeInput(t, ws, "\x03")
	time.Sleep(500 * time.Millisecond)

	writeInput(t, ws, "echo survived\n")
	waitFor(t, "post-paste echo", 10*time.Second, func() bool { return col.contains("survived") })
}
