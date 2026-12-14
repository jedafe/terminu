// Input-final cap discipline: eviction is oldest-in-finalization-order
// first, never markerless — the eviction record names the session and
// highest evicted epoch, markers count toward the cap, and the overflow
// degrades host health honestly.
package ptyhost

import (
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

func TestInputFinalCapEviction(t *testing.T) {
	h := newHarnessCfg(t, func(c *nodecfg.Config) { c.InputFinalMax = 2 })
	waitAdopted(t, h)
	spawnOK(t, h, "s_cap", []string{"/bin/sh"})

	// finalize three epochs against cap 2: reset 1→2→3→4 finalizes 1,2,3
	for epoch := uint64(2); epoch <= 4; epoch++ {
		h.sendInput("s_cap", epoch-1, 1, []byte("x"))
		time.Sleep(20 * time.Millisecond)
		h.send(&hcontrol.InputReset{
			Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.TInputReset},
			SessionID:  "s_cap",
			InputEpoch: epoch,
			ConnID:     "conn_cap",
		})
		time.Sleep(30 * time.Millisecond)
	}

	// cap enforced: exact entries + markers never exceed 2
	ev, err := h.host.meta.readInputFinal()
	if err != nil {
		t.Fatalf("read evidence: %v", err)
	}
	total := len(ev.Evicted)
	for _, list := range ev.Sessions {
		total += len(list)
	}
	if total > 2 {
		t.Fatalf("cap violated: %d entries+markers > 2", total)
	}
	// oldest-finalized evicted first: epochs 1 and 2 are gone — the
	// marker coalesces to the highest evicted epoch because the marker
	// itself counts toward the cap, forcing the second eviction
	if ev.Evicted["s_cap"] != 2 {
		t.Fatalf("eviction marker = %v want s_cap:2", ev.Evicted)
	}
	kept := ev.Sessions["s_cap"]
	if len(kept) != 1 || kept[0].Epoch != 3 {
		t.Fatalf("exact entries = %+v want only epoch 3", kept)
	}
	if !ev.Overflow {
		t.Fatalf("overflow not recorded in evidence")
	}
	// in-memory evidence matches — eviction is real, not file-only
	h.host.mu.Lock()
	s := h.host.sessions["s_cap"]
	h.host.mu.Unlock()
	s.mu.Lock()
	for _, f := range s.inputFinal {
		if f.Epoch != 3 {
			t.Fatalf("in-memory epoch %d survived eviction — only 3 may remain", f.Epoch)
		}
	}
	s.mu.Unlock()
	// health degrades honestly
	h.host.mu.Lock()
	if !h.host.inputFinalOverflow {
		t.Fatalf("host overflow health not set")
	}
	h.host.mu.Unlock()

	// the per-session eviction marker rides the inventory wire — central
	// learns exactly which sessions carry coarse uncertainty. The
	// disconnect itself finalizes the open epoch 4 first, cascading one
	// further eviction: marker through 3, exact entries only epoch 4.
	h.closeConn()
	h.readopt()
	var inv *hcontrol.InventorySession
	for i := range h.inventory.Sessions {
		if h.inventory.Sessions[i].SessionID == "s_cap" {
			inv = &h.inventory.Sessions[i]
		}
	}
	if inv == nil {
		t.Fatalf("session missing from inventory")
	}
	if inv.InputFinalEvictedThrough == nil {
		t.Fatalf("inventory eviction marker missing")
	}
	if *inv.InputFinalEvictedThrough != 3 {
		t.Fatalf("inventory eviction marker = %d want 3 after disconnect finalization", *inv.InputFinalEvictedThrough)
	}
	if len(inv.InputFinal) != 1 || inv.InputFinal[0].Epoch != 4 {
		t.Fatalf("inventory exact entries = %+v want only epoch 4", inv.InputFinal)
	}
	if !h.inventory.InputFinalOverflow {
		t.Fatalf("inventory host-level overflow not set")
	}
}

// TestInputFinalAckReleasesCap: acknowledgment is the only non-eviction
// path releasing evidence — after ack the exact entries drop and no
// overflow degradation appears.
func TestInputFinalAckReleasesCap(t *testing.T) {
	h := newHarnessCfg(t, func(c *nodecfg.Config) { c.InputFinalMax = 2 })
	waitAdopted(t, h)
	spawnOK(t, h, "s_ack", []string{"/bin/sh"})

	h.sendInput("s_ack", 1, 1, []byte("x"))
	time.Sleep(20 * time.Millisecond)
	h.send(&hcontrol.InputReset{
		Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.TInputReset},
		SessionID:  "s_ack",
		InputEpoch: 2,
		ConnID:     "conn_ack",
	})
	time.Sleep(30 * time.Millisecond)
	h.send(&hcontrol.InputFinalAck{
		Envelope:     hcontrol.Envelope{V: 1, Type: hcontrol.TInputFinalAck},
		SessionID:    "s_ack",
		ThroughEpoch: 1,
	})
	time.Sleep(100 * time.Millisecond)
	ev, err := h.host.meta.readInputFinal()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(ev.Sessions["s_ack"]) != 0 {
		t.Fatalf("acked evidence survived: %+v", ev.Sessions)
	}
	if ev.Overflow {
		t.Fatalf("acknowledged evidence degraded as overflow")
	}
}
