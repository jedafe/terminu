// Ref: .teos/sections/15-remote-node-daemon.md (loss repair ordering).
// Regression: fanout items reach an attached client in exact mirror
// order — bytes and barriers interleaved as appended. §15 is explicit:
// central "never applies pre-frontier bytes after the checkpoint." The
// pre-fix design fanned bytes and barriers into SEPARATE channels,
// leaving the interleave to the consumer's select — random among ready
// cases — so a byte frame appended before a barrier could be delivered
// after it whenever the consumer fell behind, and losses are exactly
// the high-output moments when consumers fall behind. One channel is
// the only structure that makes the order honest.
package nodecentral

import (
	"testing"
)

func TestFanoutPreservesItemOrder(t *testing.T) {
	mir := newMirror("s_ord", "n_ord", 1<<20)
	c := &Client{
		C: make(chan OutItem, 64),
		A: make(chan Advisory, 4),
	}
	mir.mu.Lock()
	mir.clients[c] = struct{}{}
	mir.mu.Unlock()

	// interleave: bytes, barrier, bytes, barrier, bytes — the live-loss
	// shape where pre-frontier output, the checkpoint, and post-frontier
	// output must arrive strictly in append order
	lf, lt := uint64(100), uint64(199)
	type want struct {
		isBarrier bool
		seq       uint64
	}
	var wants []want

	if err := mir.acceptOutput(0, make([]byte, 100)); err != nil {
		t.Fatalf("acceptOutput pre: %v", err)
	}
	wants = append(wants, want{false, 0})
	mir.appendBarrier(itemLoss, &lf, &lt, 500, nil, nil, "test loss")
	wants = append(wants, want{true, 100})
	mir.resetContinuity(500)
	if err := mir.acceptOutput(500, make([]byte, 50)); err != nil {
		t.Fatalf("acceptOutput post: %v", err)
	}
	wants = append(wants, want{false, 101})

	for i, w := range wants {
		select {
		case item := <-c.C:
			if w.isBarrier {
				if item.Barrier == nil {
					t.Fatalf("item %d: want barrier, got byte frame", i)
				}
				if item.Barrier.Seq != w.seq {
					t.Fatalf("item %d: barrier seq %d want %d", i, item.Barrier.Seq, w.seq)
				}
			} else {
				if item.Barrier != nil {
					t.Fatalf("item %d: want byte frame, got barrier", i)
				}
				seq := uint64(0)
				for _, b := range item.Frame[:8] {
					seq = seq*256 + uint64(b)
				}
				if seq != w.seq {
					t.Fatalf("item %d: frame seq %d want %d", i, seq, w.seq)
				}
			}
		default:
			t.Fatalf("item %d missing from fanout channel", i)
		}
	}
	// nothing extra — fanout is exactly the appended truth
	select {
	case extra := <-c.C:
		t.Fatalf("unexpected extra fanout item: %+v", extra)
	default:
	}
}

// A client too slow for barrier truth is dropped — never served a
// stream with the checkpoint silently missing, since bytes after it
// would render as false continuity.
func TestFanoutBarrierDropsSlowClient(t *testing.T) {
	mir := newMirror("s_slow", "n_slow", 1<<20)
	c := &Client{
		C: make(chan OutItem, 1), // one slot — fills on the first byte frame
		A: make(chan Advisory, 4),
	}
	mir.mu.Lock()
	mir.clients[c] = struct{}{}
	mir.mu.Unlock()

	if err := mir.acceptOutput(0, make([]byte, 10)); err != nil {
		t.Fatalf("acceptOutput: %v", err)
	}
	lf, lt := uint64(0), uint64(9)
	mir.appendBarrier(itemLoss, &lf, &lt, 500, nil, nil, "test")
	mir.resetContinuity(500)

	// the barrier could not be queued behind the undrained byte frame —
	// the client is dropped rather than served a barrier-less stream
	mir.mu.Lock()
	_, still := mir.clients[c]
	mir.mu.Unlock()
	if still {
		t.Fatal("slow client survived a barrier it could not receive")
	}
	select {
	case _, ok := <-c.C:
		if ok {
			// drain the queued frame, then the close must follow
			if _, ok2 := <-c.C; ok2 {
				t.Fatal("channel not closed after drop")
			}
		}
	default:
		t.Fatal("dropped client channel never closed")
	}
}
