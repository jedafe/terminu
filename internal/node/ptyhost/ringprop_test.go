// Property probe: byteRing against a flat reference model under random
// append/read workloads — positions, content, eviction, and budget must
// agree exactly, because the relay's credit arithmetic rides on them.
package ptyhost

import (
	"math/rand"
	"testing"
)

func TestRingPropertyAgainstModel(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for trial := 0; trial < 200; trial++ {
		capBytes := 4096 + rng.Intn(60000)
		r := newByteRing(capBytes)
		model := []byte{} // the full conceptual stream
		for step := 0; step < 60; step++ {
			n := 1 + rng.Intn(9000)
			chunk := make([]byte, n)
			rng.Read(chunk)
			r.append(chunk)
			model = append(model, chunk...)
			// invariant check after every append: ring positions vs model
			base, next := r.positions()
			if next != uint64(len(model)) {
				t.Fatalf("trial %d step %d: next=%d model len=%d", trial, step, next, len(model))
			}
			// content validation at random positions within retention
			for probe := 0; probe < 4; probe++ {
				pos := base
				if next > base {
					pos = base + uint64(rng.Int63n(int64(next-base)))
				}
				max := 1 + rng.Intn(3000)
				out, avail := r.read(pos, max)
				if !avail {
					t.Fatalf("trial %d step %d: pos %d in [%d,%d) unavailable", trial, step, pos, base, next)
				}
				if len(out) > max {
					t.Fatalf("trial %d step %d: read(%d,%d) len %d over budget", trial, step, pos, max, len(out))
				}
				// content must equal model bytes exactly
				for i, b := range out {
					if int(pos)+i >= len(model) {
						t.Fatalf("trial %d step %d: read beyond stream end", trial, step)
					}
					if model[int(pos)+i] != b {
						t.Fatalf("trial %d step %d: content mismatch at pos %d+%d", trial, step, pos, i)
					}
				}
				// contiguity: within retention, read returns min(max, next-pos)
				wantLen := max
				if avail2 := int(next - pos); avail2 < wantLen {
					wantLen = avail2
				}
				if len(out) != wantLen {
					t.Fatalf("trial %d step %d: read(%d,%d) len %d want %d (base=%d next=%d)", trial, step, pos, max, len(out), wantLen, base, next)
				}
			}
			// size bound: retained bytes never exceed cap
			if next-base > uint64(capBytes) {
				t.Fatalf("trial %d step %d: retention %d exceeds cap %d", trial, step, next-base, capBytes)
			}
		}
	}
}
