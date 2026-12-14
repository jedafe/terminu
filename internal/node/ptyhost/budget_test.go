// Resource budget evidence (§15): the measurement gate binding 7.04
// completion. Marginal host memory is measured at the maximum-dimension
// filled-scrollback case — 512x256 visible grid plus 1000 scrollback rows
// plus a full 512 KiB ring — the worst case the protocol dimension ceiling
// permits. Numbers are reported for the corpus record; assertions are
// loose sanity bounds that catch catastrophic regression only.
package ptyhost

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/screen"
)

func heapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func TestMemoryBudgetMaxSession(t *testing.T) {
	before := heapAlloc()

	// worst-case geometry: maximum protocol dimensions, full scrollback
	scr := screen.New(512, 256, 1000)
	ring := newByteRing(512 * 1024)

	// fill the ring to cap and the screen model including scrollback:
	// 1300 rows of 500 visible columns forces 1044+ rows through scrollback
	line := strings.Repeat("x", 500) + "\r\n"
	flood := []byte(strings.Repeat(line, 1300))
	for len(flood) > 0 {
		n := len(flood)
		if n > 16384 {
			n = 16384
		}
		chunk := flood[:n]
		flood = flood[n:]
		ring.append(chunk)
		scr.Write(chunk)
	}
	// a full visible-grid repaint so every visible cell is nonblank too
	var grid bytes.Buffer
	grid.WriteString("\x1b[H")
	row := strings.Repeat("y", 510) + "\r\n"
	for i := 0; i < 256; i++ {
		grid.WriteString(row)
	}
	scr.Write(grid.Bytes())

	after := heapAlloc()
	marginal := after - before
	ringBase, ringNext := ring.positions()
	t.Logf("max-session marginal heap: %.2f MiB (ring %d bytes retained, base=%d next=%d, scrollback rows=%d)",
		float64(marginal)/(1<<20), ringNext-ringBase, ringBase, ringNext, scr.ScrollbackLen())

	// analytic expectation (§15): ~2 MiB visible grid + ~8 MiB scrollback +
	// 0.5 MiB ring + encode slack — the dimension-dependent term is shared
	// with existing local/SSH sessions, not a node regression. Hard sanity
	// bound: 3x the analytic figure catches structural blowup only.
	if marginal > 40*1024*1024 {
		t.Fatalf("marginal heap %.2f MiB exceeds 40 MiB sanity bound", float64(marginal)/(1<<20))
	}
	if scr.ScrollbackLen() == 0 {
		t.Fatalf("scrollback never filled — measurement invalid")
	}
	if ringNext-ringBase < 500*1024 {
		t.Fatalf("ring not at cap — measurement invalid: %d bytes", ringNext-ringBase)
	}
}

// TestMemoryBudgetDefaultSession measures the default-geometry case the
// §15 per-session arithmetic actually budgets for.
func TestMemoryBudgetDefaultSession(t *testing.T) {
	before := heapAlloc()
	scr := screen.New(80, 24, 1000)
	ring := newByteRing(512 * 1024)
	line := strings.Repeat("x", 78) + "\r\n"
	flood := []byte(strings.Repeat(line, 1100))
	for len(flood) > 0 {
		n := len(flood)
		if n > 16384 {
			n = 16384
		}
		ring.append(flood[:n])
		scr.Write(flood[:n])
		flood = flood[n:]
	}
	after := heapAlloc()
	t.Logf("default-session marginal heap: %.2f MiB (scrollback %d rows)",
		float64(after-before)/(1<<20), scr.ScrollbackLen())
	if after-before > 6*1024*1024 {
		t.Fatalf("default-session marginal %.2f MiB exceeds sanity bound", float64(after-before)/(1<<20))
	}
}
