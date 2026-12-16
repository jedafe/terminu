// Ref: .teos/sections/15-remote-node-daemon.md (Output stream truth).
// Regression: accepting a loss/checkpoint frontier reissues credit from
// the NEW frontier. The spec is explicit: "central must reissue credit
// from that new frontier rather than waiting forever for post-frontier
// bytes the old grant still forbids." The geometry is the ordinary
// post-partition one: central's cursor stalled at P with grant P+credit,
// production continued, and by the time the loss surfaces the ring's
// base — and with it every replayable byte — sits beyond the old grant.
// Without the reissue no byte can ever flow: grants renew only on
// received output, and no output can be received inside the frontier —
// a permanent silent stall on a healthy channel.
package nodecentral

import (
	"context"
	"testing"

	"github.com/jedafe/terminu/internal/node/ncontrol"
)

func grantsFor(ws *fakeWS, sessionID string) []uint64 {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	var out []uint64
	for _, raw := range ws.frames {
		frame, err := ncontrol.DecodeControl(raw)
		if err != nil {
			continue
		}
		if g, ok := frame.(*ncontrol.OutputGrant); ok && g.SessionID == sessionID {
			out = append(out, g.GrantUpto)
		}
	}
	return out
}

func TestStreamLossReissuesCreditFromRepairFrontier(t *testing.T) {
	ch, ws := testChannel(t)
	m := ch.m
	credit := uint64(m.cfg.NodeOutputCreditKB * 1024)

	mir := m.RegisterMirror("s_loss", ch.nodeID)
	// mirror consumed contiguously to position 1000 — the stale grant a
	// resume issued was 1000+credit
	if err := mir.acceptOutput(0, make([]byte, 1000)); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}

	// the loss surfaces after a long stall: the repair frontier — and
	// every byte the relay could still send — sits far beyond the stale
	// grant frontier 1000+credit
	repair := uint64(1000) + credit*4
	if err := m.streamLoss(context.Background(), ch, &ncontrol.StreamLoss{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TStreamLoss},
		SessionID: "s_loss",
		LostFrom:  1000,
		LostTo:    repair - 1,
		RepairSeq: repair,
	}); err != nil {
		t.Fatalf("streamLoss: %v", err)
	}

	// credit must be reissued at or beyond the new frontier — anything
	// less leaves the relay forbidden from every byte that exists
	var covering []uint64
	for _, g := range grantsFor(ws, "s_loss") {
		if g >= repair+credit {
			covering = append(covering, g)
		}
	}
	if len(covering) == 0 {
		t.Fatalf("no grant at or beyond repair frontier %d+credit after loss acceptance — post-frontier bytes are forbidden forever: grants %v",
			repair, grantsFor(ws, "s_loss"))
	}
}

// The reissue is monotonic with the pre-loss high-water: the spec
// forbids the frontier ever dropping within one continuous mirror, since
// bytes already permitted in flight must stay honestly retransmissible.
func TestStreamLossReissueNeverRegresses(t *testing.T) {
	ch, ws := testChannel(t)
	m := ch.m
	credit := uint64(m.cfg.NodeOutputCreditKB * 1024)

	mir := m.RegisterMirror("s_mono", ch.nodeID)
	if err := mir.acceptOutput(0, make([]byte, 5000)); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	// a small loss: the repair frontier is barely ahead — the reissue
	// must still land at repair+credit, never below the consumption
	// high-water 5000+credit it replaces... repair beyond consumption is
	// the loss invariant, so repair+credit is always the larger frontier
	repair := uint64(5000) + credit/2
	if err := m.streamLoss(context.Background(), ch, &ncontrol.StreamLoss{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TStreamLoss},
		SessionID: "s_mono",
		LostFrom:  5000,
		LostTo:    repair - 1,
		RepairSeq: repair,
	}); err != nil {
		t.Fatalf("streamLoss: %v", err)
	}
	for _, g := range grantsFor(ws, "s_mono") {
		if g < repair {
			t.Fatalf("grant %d below repair frontier %d — regression within one mirror", g, repair)
		}
	}
}
