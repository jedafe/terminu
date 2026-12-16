// Ref: .teos/sections/15-remote-node-daemon.md (Output stream truth).
// Regression: ring overrun on a LIVE relay is explicit, never silent.
// The spec's acceptance contract — "ring overflow produces explicit loss
// evidence plus structured snapshot repair, never fabricated byte
// continuity" — and §15's backpressure rule — central may withhold
// credit as backpressure "in which case any resulting ring loss is
// explicit rather than silent" — both contemplate exactly this geometry:
// credit-starved relay, production continuing, eviction overtaking the
// cursor. Closing the relay and waiting for a resume nothing sends is
// the silent freeze the contract forbids: within one healthy incarnation
// the loss never surfaces, output never resumes, and the frozen mirror
// is indistinguishable from an idle terminal.
package ptyhost

import (
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

func TestRingOverrunLiveRelayEmitsLoss(t *testing.T) {
	h := newHarness(t)
	waitAdopted(t, h)

	// rate-limited producer, small initial grant: the relay drains to
	// the credit frontier in its first pass and parks there while
	// production continues — the exact geometry of central withholding
	// renewal as backpressure. Production must be slower than the pump:
	// a full-speed yes fills the ring before the relay's first drain,
	// and the honest loss then starts at zero — true, but useless for
	// verifying interval exactness. ~500KB/s fills 64KB in ~130ms; the
	// pump drains the 8KB grant in microseconds — margin, not luck.
	sp := spawnFrame("s_ovr", "op_ovr", 80, 24, []string{"/bin/sh", "-c",
		"while true; do printf '%1024s' x; sleep 0.002; done"})
	sp.Output.GrantUpto = 8192
	// ring large enough that the relay drains to the credit frontier
	// before eviction can overtake it — the overrun then happens against
	// a cursor parked at the grant, exactly the backpressure geometry
	sp.Output.BufferKB = 64
	h.send(sp)
	res := h.waitControl(func(f any) bool {
		r, ok := f.(*hcontrol.SpawnResult)
		return ok && r.SessionID == "s_ovr"
	}, "spawned", 5*time.Second).(*hcontrol.SpawnResult)
	if res.Outcome != hcontrol.Spawned {
		t.Fatalf("not spawned")
	}

	// wait until ring eviction has overrun the stalled relay cursor:
	// production continues into the tiny ring, base advances past the
	// credit frontier the relay is parked at
	deadline := time.Now().Add(5 * time.Second)
	overrun := false
	for time.Now().Before(deadline) {
		h.host.mu.Lock()
		s := h.host.sessions["s_ovr"]
		h.host.mu.Unlock()
		base, _ := s.ring.positions()
		s.mu.Lock()
		cursor := s.relayCursor
		s.mu.Unlock()
		if base > cursor && cursor > 0 {
			overrun = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !overrun {
		t.Fatal("ring never overran the stalled relay — test geometry broken")
	}

	// now credit arrives — the geometry of congestion clearing. The pump
	// wakes with the cursor evicted: the loss must surface EXPLICITLY on
	// this live incarnation, and output must continue — never the silent
	// freeze of a closed relay nothing resumes.
	h.send(&hcontrol.OutputGrant{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TOutputGrant},
		SessionID: "s_ovr",
		GrantUpto: 1 << 40,
	})
	loss := h.waitControl(func(f any) bool {
		l, ok := f.(*hcontrol.StreamLoss)
		return ok && l.SessionID == "s_ovr"
	}, "proactive stream_loss on live overrun", 5*time.Second).(*hcontrol.StreamLoss)
	if loss.LostTo < loss.LostFrom {
		t.Fatalf("loss interval inverted: [%d, %d]", loss.LostFrom, loss.LostTo)
	}
	// exactness, not approximate truth: the relay drained to the credit
	// frontier and parked — the loss must start exactly there, never at
	// a fabricated zero and never past bytes central never received
	if loss.LostFrom != 8192 {
		t.Fatalf("lost_from = %d, want exactly the parked credit frontier 8192", loss.LostFrom)
	}
	t.Logf("proactive loss: [%d, %d] repair at %d", loss.LostFrom, loss.LostTo, loss.RepairSeq)

	// the repair snapshot follows before post-frontier output, exactly as
	// the ordered-checkpoint contract requires of any loss
	if loss.SnapshotID != "" {
		// detection snapshots legitimately share the wire — the repair
		// checkpoint is the one carrying this loss's snapshot identity,
		// never just any capture of the session
		snap := h.waitBinary(func(b *binCapture) bool {
			return b.hdr.Type == hcontrol.BSnapshot && b.hdr.SessionID == "s_ovr" &&
				b.hdr.Purpose == hcontrol.PurposeRepair && b.hdr.SnapshotID == loss.SnapshotID
		}, "overrun repair snapshot", 5*time.Second)
		if snap.hdr.Seq != loss.RepairSeq {
			t.Fatalf("snapshot seq %d != repair frontier %d", snap.hdr.Seq, loss.RepairSeq)
		}
	}

	// and output resumes: post-frontier bytes flow contiguously starting
	// at the repair frontier — the stream is live again, not frozen
	out, _ := h.drainOutput("s_ovr", loss.RepairSeq, 512, 5*time.Second)
	if len(out) < 512 {
		t.Fatalf("post-loss output never resumed — drained %d bytes, want 512+ contiguous from the repair frontier", len(out))
	}
}
