// Ref: .teos/sections/15-remote-node-daemon.md (cold-start repair) — the
// cold-start checkpoint barrier must land at the exact stream frontier:
// after every pre-frontier byte and before any post-frontier byte. The
// pre-fix central appended no checkpoint at all on the snapshot-success
// path (only capture failures produced one, because stream_loss is the
// only frame that carried identity), so a central restart presented the
// rehydrated byte stream as continuous history — the exact fabrication
// the checkpoint contract exists to forbid. The barrier is appended when
// the ordered snapshot binary arrives because that frame's position IS
// the frontier.
package nodecentral

import (
	"context"
	"testing"

	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

func testGrid(t *testing.T) []byte {
	t.Helper()
	g := &gridv1.Grid{
		Cols: 4, Rows: 2, CursorX: 0, CursorY: 0, CursorVisible: true,
		Cells:   make([][]gridv1.Cell, 2),
		Wrapped: []bool{false, false},
	}
	for y := range g.Cells {
		g.Cells[y] = make([]gridv1.Cell, 4)
		for x := range g.Cells[y] {
			g.Cells[y][x] = gridv1.Cell{Width: 1, FG: gridv1.ColorDefault, BG: gridv1.ColorDefault}
		}
	}
	wire, err := gridv1.Compress(gridv1.Encode(g))
	if err != nil {
		t.Fatalf("compress grid: %v", err)
	}
	return wire
}

func TestColdStartCheckpointLandsAtSnapshotFrontier(t *testing.T) {
	ch, _ := testChannel(t)
	m := ch.m
	mir := m.RegisterMirror("s_cold", ch.nodeID)

	// cold resume: stream_state carries the capture identity — no barrier
	// yet, because the frontier is the snapshot frame's ordered position,
	// not the control frame's arrival
	snapID := "snap_cold1"
	if err := m.streamState(context.Background(), ch, &ncontrol.StreamState{
		Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TStreamState},
		SessionID:  "s_cold",
		SnapshotID: &snapID,
	}); err != nil {
		t.Fatalf("streamState: %v", err)
	}
	mir.mu.Lock()
	for _, it := range mir.items {
		if it.kind != itemBytes {
			t.Fatalf("checkpoint barrier appended before the snapshot frame — pre-frontier bytes would paint after it")
		}
	}
	mir.mu.Unlock()

	// pre-frontier bytes rehydrate first — contiguous from the ring base
	if err := mir.acceptOutput(0, []byte("pre-frontier")); err != nil {
		t.Fatalf("pre-frontier accept: %v", err)
	}

	// the ordered snapshot binary resolves the checkpoint exactly here
	if err := m.snapshotBytes(context.Background(), ch, &ncontrol.BinaryHeader{
		V: 1, Type: ncontrol.BSnapshot, SessionID: "s_cold", Seq: 12,
		SnapshotID: snapID, Purpose: "repair", Encoding: "screen-grid.v1+gzip",
	}, testGrid(t)); err != nil {
		t.Fatalf("snapshotBytes: %v", err)
	}

	// post-frontier output continues contiguously after the frontier
	if err := mir.acceptOutput(12, []byte("post")); err != nil {
		t.Fatalf("post-frontier accept: %v", err)
	}

	// the client-facing order is bytes, then the checkpoint, then bytes —
	// and the checkpoint carries the snapshot identity and frontier
	mir.mu.Lock()
	defer mir.mu.Unlock()
	if len(mir.items) != 3 {
		t.Fatalf("items = %d, want bytes+checkpoint+bytes", len(mir.items))
	}
	if mir.items[0].kind != itemBytes || mir.items[1].kind != itemCheckpoint || mir.items[2].kind != itemBytes {
		t.Fatalf("item order = %c%c%c, want bytes/checkpoint/bytes", mir.items[0].kind, mir.items[1].kind, mir.items[2].kind)
	}
	bar := mir.items[1]
	if bar.snapshotID == nil || *bar.snapshotID != snapID {
		t.Fatalf("checkpoint snapshot id = %v, want %s", bar.snapshotID, snapID)
	}
	if bar.repairSeq != 12 {
		t.Fatalf("checkpoint repair frontier = %d, want the snapshot frame's ordered position 12", bar.repairSeq)
	}
	// ordinal positions: 1, 2, 3 — never byte-span arithmetic
	if mir.items[0].seq != 1 || mir.items[1].seq != 2 || mir.items[2].seq != 3 {
		t.Fatalf("positions = %d,%d,%d — want ordinal 1,2,3", mir.items[0].seq, mir.items[1].seq, mir.items[2].seq)
	}
}

func TestColdStartSnapshotFailureIsImmediateUnknownReset(t *testing.T) {
	ch, _ := testChannel(t)
	m := ch.m
	mir := m.RegisterMirror("s_fail", ch.nodeID)

	// capture failure: there is no in-stream frontier marker, so the
	// checkpoint is an immediate explicit unknown-screen reset and
	// continuity re-anchors — pre-frontier bytes are honestly omitted
	snapErr := "capture_failed"
	if err := m.streamState(context.Background(), ch, &ncontrol.StreamState{
		Envelope:    ncontrol.Envelope{V: 1, Type: ncontrol.TStreamState},
		SessionID:   "s_fail",
		NextSeq:     500,
		SnapshotErr: &snapErr,
	}); err != nil {
		t.Fatalf("streamState: %v", err)
	}
	mir.mu.Lock()
	if len(mir.items) != 1 || mir.items[0].kind != itemCheckpoint {
		t.Fatalf("items = %v — want exactly one immediate checkpoint barrier", mir.items)
	}
	if mir.items[0].snapshotErr == nil || *mir.items[0].snapshotErr != snapErr {
		t.Fatalf("checkpoint error = %v, want %s", mir.items[0].snapshotErr, snapErr)
	}
	mir.mu.Unlock()
	// pre-frontier bytes are discarded as stale below the re-anchored
	// continuity — never painted as continuous history after the reset
	if err := mir.acceptOutput(100, make([]byte, 200)); err != nil {
		t.Fatalf("stale pre-frontier accept: %v", err)
	}
	if err := mir.acceptOutput(500, []byte("post")); err != nil {
		t.Fatalf("post-frontier accept: %v", err)
	}
	if got := mirrorBytes(mir); got != "post" {
		t.Fatalf("mirrored bytes = %q — pre-frontier bytes painted across the reset", got)
	}
}

func TestLossPathDoesNotDoubleCheckpoint(t *testing.T) {
	ch, _ := testChannel(t)
	m := ch.m
	mir := m.RegisterMirror("s_lossdup", ch.nodeID)

	// the loss frame is the identity carrier when loss exists — the
	// snapshot binary's arrival must not append a second barrier
	lf, lt := uint64(0), uint64(99)
	if err := m.streamLoss(context.Background(), ch, &ncontrol.StreamLoss{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TStreamLoss},
		SessionID: "s_lossdup",
		LostFrom:  lf, LostTo: lt, RepairSeq: 500,
	}); err != nil {
		t.Fatalf("streamLoss: %v", err)
	}
	mir.mu.Lock()
	barriers := 0
	for _, it := range mir.items {
		if it.kind != itemBytes {
			barriers++
		}
	}
	mir.mu.Unlock()
	if barriers != 1 {
		t.Fatalf("barriers after loss = %d, want exactly 1", barriers)
	}
	// an unrelated/pending-less snapshot frame caches but appends nothing
	if err := m.snapshotBytes(context.Background(), ch, &ncontrol.BinaryHeader{
		V: 1, Type: ncontrol.BSnapshot, SessionID: "s_lossdup", Seq: 500,
		SnapshotID: "snap_loss", Purpose: "repair", Encoding: "screen-grid.v1+gzip",
	}, testGrid(t)); err != nil {
		t.Fatalf("snapshotBytes: %v", err)
	}
	mir.mu.Lock()
	barriers = 0
	for _, it := range mir.items {
		if it.kind != itemBytes {
			barriers++
		}
	}
	mir.mu.Unlock()
	if barriers != 1 {
		t.Fatalf("barriers after snapshot arrival = %d — the loss path double-checkpointed", barriers)
	}
}

// Ref: .teos/sections/15-remote-node-daemon.md — "when a snapshot exists,
// central must have it cached before emitting output_loss": a loss frame
// carrying a snapshot identity must not reach clients before the fetch
// route can serve it, so the barrier is owed to the ordered snapshot
// frame's arrival exactly like the cold-start checkpoint — never at the
// control frame's own arrival, where a client could fetch an empty cache.
func TestLossBarrierWaitsForSnapshotCache(t *testing.T) {
	ch, _ := testChannel(t)
	m := ch.m
	mir := m.RegisterMirror("s_losspend", ch.nodeID)

	snapID := "snap_losspend"
	lf, lt := uint64(0), uint64(99)
	if err := m.streamLoss(context.Background(), ch, &ncontrol.StreamLoss{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TStreamLoss},
		SessionID: "s_losspend",
		LostFrom:  lf, LostTo: lt, RepairSeq: 500,
		SnapshotID: &snapID,
	}); err != nil {
		t.Fatalf("streamLoss: %v", err)
	}
	mir.mu.Lock()
	for _, it := range mir.items {
		if it.kind != itemBytes {
			t.Fatalf("loss barrier emitted before the snapshot is cached — a client could fetch an empty cache")
		}
	}
	mir.mu.Unlock()

	// the ordered snapshot binary resolves the owed barrier: exactly one,
	// loss-shaped, carrying the loss interval and the cache-ready identity
	if err := m.snapshotBytes(context.Background(), ch, &ncontrol.BinaryHeader{
		V: 1, Type: ncontrol.BSnapshot, SessionID: "s_losspend", Seq: 500,
		SnapshotID: snapID, Purpose: "repair", Encoding: "screen-grid.v1+gzip",
	}, testGrid(t)); err != nil {
		t.Fatalf("snapshotBytes: %v", err)
	}
	mir.mu.Lock()
	defer mir.mu.Unlock()
	barriers := 0
	for _, it := range mir.items {
		if it.kind != itemBytes {
			barriers++
		}
	}
	if barriers != 1 {
		t.Fatalf("barriers after snapshot arrival = %d, want exactly 1", barriers)
	}
	bar := mir.items[0]
	if bar.kind != itemLoss {
		t.Fatalf("barrier kind = %c, want the loss shape — clients must see the discontinuity, not a clean checkpoint", bar.kind)
	}
	if bar.lostFrom == nil || *bar.lostFrom != 0 || bar.lostTo == nil || *bar.lostTo != 99 {
		t.Fatalf("loss interval = %v..%v, want 0..99", bar.lostFrom, bar.lostTo)
	}
	if bar.snapshotID == nil || *bar.snapshotID != snapID {
		t.Fatalf("barrier snapshot id = %v, want %s", bar.snapshotID, snapID)
	}
	if bar.repairSeq != 500 {
		t.Fatalf("repair frontier = %d, want the snapshot frame's ordered position 500", bar.repairSeq)
	}
}
