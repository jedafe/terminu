// Ref: .teos/sections/15-remote-node-daemon.md (Output stream truth).
// Regression: partial overlaps are trimmed, never corruption. On a loss
// resume whose snapshot capture failed, the node's replay is not
// truncated at the repair frontier — contiguous replay chunks
// legitimately straddle the post-reset continuity point, and erroring
// them killed the channel in exactly the degraded-recovery path the
// loss contract exists to survive.
package nodecentral

import (
	"strings"
	"testing"
)

// mirrorBytes flattens the mirrored byte items in order — the renderable
// stream truth independent of chunking.
func mirrorBytes(mir *Mirror) string {
	mir.mu.Lock()
	defer mir.mu.Unlock()
	var b strings.Builder
	for _, it := range mir.items {
		if it.kind == itemBytes {
			b.Write(it.data)
		}
	}
	return b.String()
}

func TestMirrorPartialOverlapTrimsNotCorrupts(t *testing.T) {
	mir := newMirror("s", "n", 64*1024)

	// pre-loss live stream: contiguous bytes mirrored up to position 100
	if err := mir.acceptOutput(0, []byte("0123456789")); err != nil {
		t.Fatalf("initial accept: %v", err)
	}
	// loss resume with failed snapshot: continuity re-anchored at repair
	// frontier 20; the node's replay chunk straddles it — positions
	// [15, 25) in one frame, exactly what untruncated replay produces
	mir.resetContinuity(20)
	straddle := []byte("56789ABCDEFGHIJ") // positions 15..29 — crosses the frontier at 20
	if err := mir.acceptOutput(15, straddle); err != nil {
		t.Fatalf("straddling replay chunk must trim, not corrupt: %v", err)
	}
	// pre-checkpoint history stays mirrored (the barrier marks the
	// discontinuity); the post-frontier stream starts at exactly 20 —
	// the overlapped prefix "56789" trimmed away, never re-rendered
	if got := mirrorBytes(mir); got != "0123456789ABCDEFGHIJ" {
		t.Fatalf("mirrored bytes = %q, want history + post-frontier suffix %q", got, "0123456789ABCDEFGHIJ")
	}
	// contiguous continuation from the trimmed frontier (positions 30+)
	// still accepts
	if err := mir.acceptOutput(30, []byte("KLMNO")); err != nil {
		t.Fatalf("continuation after trim: %v", err)
	}
	if got := mirrorBytes(mir); got != "0123456789ABCDEFGHIJKLMNO" {
		t.Fatalf("mirrored bytes = %q, want contiguous stream", got)
	}
}

func TestMirrorFullyStaleDuplicateDiscarded(t *testing.T) {
	mir := newMirror("s", "n", 64*1024)
	if err := mir.acceptOutput(0, []byte("0123456789")); err != nil {
		t.Fatalf("initial: %v", err)
	}
	// retransmitted positions fully below the frontier: discarded silently,
	// never re-rendered, never an error
	if err := mir.acceptOutput(2, []byte("2345")); err != nil {
		t.Fatalf("stale duplicate must not error: %v", err)
	}
	if got := mirrorBytes(mir); got != "0123456789" {
		t.Fatalf("mirrored bytes = %q — stale duplicate re-rendered", got)
	}
}

func TestMirrorGenuineGapStillCorruption(t *testing.T) {
	mir := newMirror("s", "n", 64*1024)
	if err := mir.acceptOutput(0, []byte("0123456789")); err != nil {
		t.Fatalf("initial: %v", err)
	}
	// a hole — positions jumping ahead of the frontier — is the corruption
	// the strict check exists for: bytes are missing with no loss frame
	if err := mir.acceptOutput(15, []byte("FGHIJ")); err == nil {
		t.Fatal("gap accepted — missing stream_loss must stay corruption")
	}
}
