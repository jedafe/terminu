package nodecentral

import (
	"runtime"
	"testing"
)

// Measurement evidence for the §15 resource-budget gate: central's
// marginal per-node-session additions — the ordered output mirror at its
// byte cap plus one maximum repair snapshot cache entry (compressed wire
// form at the catalogued cap) plus input bookkeeping.
func TestMirrorMemoryBudget(t *testing.T) {
	const (
		retain     = 512 * 1024 // default session-buffer contract bytes
		snapWire   = 256 * 1024 // compressed wire form, cap-bounded
		iterations = 64
	)
	runtime.GC()
	runtime.GC() // settle pre-existing garbage so the delta is mirror cost
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	mirrors := make([]*Mirror, 0, iterations)
	chunk := make([]byte, 1024)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	for m := 0; m < iterations; m++ {
		mir := newMirror("s", "n", retain)
		mir.openEpoch(1)
		// fill the mirror to its byte cap with ordered items — positions
		// are byte offsets, not ordinals
		for pos := uint64(1); pos+1024 <= uint64(retain)+1; pos += 1024 {
			// distinct allocation per chunk — production payloads arrive as
			// fresh websocket reads; sharing one backing array here would
			// measure nothing
			cp := append([]byte(nil), chunk...)
			if err := mir.acceptOutput(pos, cp); err != nil {
				t.Fatalf("accept pos %d: %v", pos, err)
			}
		}
		// one maximum snapshot cache entry in wire form
		wire := make([]byte, snapWire)
		if err := mir.cacheSnapshotWire("snap_1", wire, true, 2048*1024); err != nil {
			t.Fatalf("cache snapshot: %v", err)
		}
		mirrors = append(mirrors, mir)
	}
	runtime.GC()
	runtime.GC()
	var retained runtime.MemStats
	runtime.ReadMemStats(&retained)
	// release-delta methodology: what GC recovers when the references
	// drop is the true retained cost — immune to baseline drift
	for i := range mirrors {
		mirrors[i] = nil
	}
	mirrors = nil
	runtime.GC()
	runtime.GC()
	var released runtime.MemStats
	runtime.ReadMemStats(&released)
	delta := int64(retained.HeapInuse) - int64(released.HeapInuse)
	perSession := float64(delta) / iterations / 1024 / 1024
	t.Logf("central mirror additions: %.2f MiB per node session (mirror at %d KiB cap + %d KiB wire snapshot + bookkeeping), %d iterations",
		perSession, retain/1024, snapWire/1024, iterations)

}
