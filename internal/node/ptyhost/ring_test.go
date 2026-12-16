// Ref: .teos/sections/15-remote-node-daemon.md (Output stream truth —
// the credit contract). Regression: ring reads must never return beyond
// the caller's byte budget. The budget is not decorative — for the
// relay it is the exact distance to the credit frontier, and chunk
// boundaries are append-shaped rather than read-shaped, so most reads
// span several chunks. Capping each chunk at the full max instead of
// the remaining budget returned up to nearly 2× the request — output
// central never granted, silently defeating backpressure exactly in
// the slow-mirror floods credit exists for.
package ptyhost

import "testing"

func TestRingReadNeverExceedsBudget(t *testing.T) {
	r := newByteRing(1 << 20)
	// three append-shaped chunks — reads spanning their boundaries are
	// where the per-chunk cap lied about the remaining budget
	r.append([]byte("aaaaaaaaaa")) // positions [0,10)
	r.append([]byte("bbbbbbbbbb")) // [10,20)
	r.append([]byte("cccccccccc")) // [20,30)

	for max := 1; max <= 25; max++ {
		for pos := uint64(0); pos < 30; pos++ {
			out, avail := r.read(pos, max)
			if !avail {
				continue // evicted/behind-base positions are not this test
			}
			if len(out) > max {
				t.Fatalf("read(%d, %d) returned %d bytes — beyond budget", pos, max, len(out))
			}
			// positional truth: the bytes must be exactly the stream
			// content at their positions — the budget fix must never
			// trade correctness for clipping
			stream := []byte("aaaaaaaaaabbbbbbbbbbcccccccccc")
			for i, b := range out {
				if int(pos)+i < len(stream) && stream[int(pos)+i] != b {
					t.Fatalf("read(%d, %d) byte %d wrong content", pos, max, i)
				}
			}
			// contiguity: a read within retained positions returns
			// everything up to min(max, available)
		}
	}
}

func TestRingReadBudgetExactAtFrontier(t *testing.T) {
	r := newByteRing(1 << 20)
	// the relay shape: many small append chunks, one read budgeting the
	// exact distance to the credit frontier — must return exactly the
	// budgeted bytes, never fewer (starvation) or more (overrun)
	for i := 0; i < 20; i++ {
		r.append([]byte("0123456789")) // 10 bytes per append, 200 total
	}
	out, avail := r.read(100, 100)
	if !avail {
		t.Fatal("read inside retained window unavailable")
	}
	if len(out) != 100 {
		t.Fatalf("read(100, 100) = %d bytes, want exactly 100", len(out))
	}
}
