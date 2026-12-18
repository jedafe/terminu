// Inventory reconciliation and steady-state frame truth. Central must
// durably incorporate inventory evidence before inventory_ack, and no
// session-affecting operation dispatches before reconciliation completes.
package nodecentral

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// reconcileInventory durably incorporates one logical inventory, then
// answers inventory_ack. Every transition is idempotent — a repeated
// tombstone/generation/input-final fact must not duplicate state or noise.
func (m *Manager) reconcileInventory(ctx context.Context, ch *channel, parts []*ncontrol.Inventory) error {
	// assemble the logical inventory
	var (
		sessions    []ncontrol.InventorySession
		tombstones  []ncontrol.Tombstone
		generations []ncontrol.GenerationState
		spawnEv     []ncontrol.SpawnEvidence
		installMode string
		bootID      string
	)
	for _, p := range parts {
		sessions = append(sessions, p.Sessions...)
		tombstones = append(tombstones, p.Tombstones...)
		generations = append(generations, p.Generations...)
		spawnEv = append(spawnEv, p.SpawnEvidence...)
		if p.Part == 0 {
			installMode = p.InstallMode
			bootID = p.BootID
		}
	}

	// 1. node facts: last-seen, reported metadata — diagnostic, never authz
	if err := m.q.TouchNodeLastSeen(ctx, gen.TouchNodeLastSeenParams{
		LastConnID: ch.connID,
		ID:         ch.nodeID,
	}); err != nil {
		return fmt.Errorf("touch node: %w", err)
	}
	_ = m.q.UpdateNodeReportedFacts(ctx, gen.UpdateNodeReportedFactsParams{
		BootID:       bootID,
		BuildVersion: ch.buildVer,
		InstallMode:  installMode,
		ID:           ch.nodeID,
	})

	// 2. per-session reconciliation against central rows
	rows, err := m.q.ListNodeTargetSessions(ctx)
	if err != nil {
		return fmt.Errorf("list node sessions: %w", err)
	}
	type invKey struct{ sid string }
	liveInv := map[string]ncontrol.InventorySession{}
	for _, s := range sessions {
		liveInv[s.SessionID] = s
	}
	tombByID := map[string]ncontrol.Tombstone{}
	for _, t := range tombstones {
		tombByID[t.SessionID] = t
	}
	genDead := map[string]string{} // generation key → dead state
	for _, g := range generations {
		if g.State == "dead_crashed" || g.State == "dead_on_older_boot" {
			genDead[g.Generation] = g.State
		}
	}

	var reconciled []string
	for _, row := range rows {
		if row.TargetID != ch.nodeID {
			continue
		}
		if row.State == "done" || row.State == "error" || row.State == "ended" {
			continue // terminal rows need no reconciliation
		}
		inv, live := liveInv[row.ID]
		switch {
		case live:
			// restore/reconcile truth without duplicate spawn
			if err := m.adoptLiveSession(ctx, ch, row, inv); err != nil {
				slog.Warn("adopt live session failed", "session", row.ID, "err", err)
				continue
			}
			reconciled = append(reconciled, row.ID)
		case func() bool { _, ok := tombByID[row.ID]; return ok }():
			t := tombByID[row.ID]
			if err := m.reconcileExited(ctx, row, t); err != nil {
				slog.Warn("reconcile tombstone failed", "session", row.ID, "err", err)
			}
			reconciled = append(reconciled, row.ID)
		default:
			// absent — evidence class decides
			m.reconcileAbsent(ctx, row, ch, genDead, bootID)
		}
	}

	// 3. unknown inventory sessions are divergent/unmanaged evidence —
	// never re-created, never auto-terminated (§15 reconciliation truth)
	centralKnown := map[string]bool{}
	for _, row := range rows {
		centralKnown[row.ID] = true
	}
	for sid := range liveInv {
		if !centralKnown[sid] {
			slog.Warn("inventory session unknown centrally — divergent unmanaged evidence",
				"session", sid, "node", ch.nodeID)
		}
	}

	// 4. durable acknowledgment — only now may the node drop evidence
	ack := &ncontrol.InventoryAck{
		Envelope:           ncontrol.Envelope{V: 1, Type: ncontrol.TInventoryAck},
		ConnID:             ch.connID,
		ReconciledSessions: reconciled,
	}
	for _, t := range tombstones {
		ack.TombstonesAcked = append(ack.TombstonesAcked, t.SessionID)
	}
	for _, g := range generations {
		if g.State == "dead_crashed" || g.State == "dead_on_older_boot" ||
			(g.State == "retiring" || g.State == "unmanaged") && g.LiveSessions == 0 {
			ack.GenerationsAcked = append(ack.GenerationsAcked, ncontrol.GenerationAck{
				Generation: g.Generation, Instance: g.Instance,
			})
		}
	}
	for _, s := range sessions {
		for _, f := range s.InputFinal {
			ack.InputFinalAcked = append(ack.InputFinalAcked, ncontrol.InventoryEntryAck{
				SessionID: s.SessionID, ThroughEpoch: f.Epoch,
			})
		}
	}
	if err := ch.writeControl(ctx, ack); err != nil {
		return fmt.Errorf("inventory_ack write: %w", err)
	}

	// 5. resume every live mirrored session — the mandatory reconciliation
	// frame even when output mirroring will be closed.
	for _, s := range sessions {
		if !centralKnown[s.SessionID] {
			continue
		}
		if err := m.resumeSession(ctx, ch, s); err != nil {
			slog.Warn("resume dispatch failed", "session", s.SessionID, "err", err)
		}
	}

	// 6. drain queued terminate ops for this node — offline queueing is
	// durable intent; channel reconciliation is exactly where it may
	// discharge. Claim semantics make the drain race-safe against the
	// replaced-channel edge.
	m.drainQueuedOps(ctx, ch)
	return nil
}

// drainQueuedOps discharges queued terminate ops for one node in
// creation order — spawn never queues, so only termination drains here.
func (m *Manager) drainQueuedOps(ctx context.Context, ch *channel) {
	ops, err := m.q.ListOpenNodeOps(ctx)
	if err != nil {
		slog.Warn("queued-op drain scan failed", "err", err)
		return
	}
	for _, op := range ops {
		if op.Kind != "terminate" || op.State != "queued" || !op.NodeID.Valid || op.NodeID.String != ch.nodeID {
			continue
		}
		claimed, err := m.q.ClaimNodeOp(ctx, op.ID)
		if err != nil || claimed == 0 {
			continue // already claimed by a racing incarnation
		}
		if !op.SessionID.Valid {
			m.closeOp(ctx, op.ID, "failed", "dispatch", "unknown_session")
			continue
		}
		if err := ch.writeControl(ctx, &ncontrol.Terminate{
			Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TTerminate},
			OpID:      op.ID,
			SessionID: op.SessionID.String,
		}); err != nil {
			slog.Warn("queued terminate dispatch failed", "op", op.ID, "err", err)
			m.closeOp(ctx, op.ID, "interrupted", "dispatch", "")
			continue
		}
		slog.Info("queued terminate dispatched", "op", op.ID, "session", op.SessionID.String)
		m.emitEvent("node.operation", map[string]any{
			"op_id": op.ID, "node_id": ch.nodeID, "kind": "terminate", "state": "running",
		})
	}
}

// adoptLiveSession restores central mirror truth for a session the node
// still owns — never a duplicate spawn.
func (m *Manager) adoptLiveSession(ctx context.Context, ch *channel, row gen.ListNodeTargetSessionsRow, inv ncontrol.InventorySession) error {
	mir := m.ensureMirror(row.ID, ch.nodeID)
	// input truth: adopt the host's positions; the epoch itself is
	// replaced by the resume boundary (host opens central's new epoch)
	// narrow-write discipline: adoption records generation/process truth
	// only. Input positions persist at the resume boundary where central's
	// allocation and the inventory evidence combine in one write — the
	// durable epoch is central's monotonic allocation high-water, never
	// node-reported truth (a failed resume round can leave central ahead
	// of what the host reports; regression corrupts the evidence chain).
	if err := m.q.UpdateSessionGenerationTruth(ctx, gen.UpdateSessionGenerationTruthParams{
		ProcessTruthAt:     sql.NullString{String: m.now().UTC().Format(time.RFC3339), Valid: true},
		GenerationKey:      inv.Generation,
		GenerationInstance: inv.Instance,
		ID:                 row.ID,
	}); err != nil {
		return err
	}
	ch.sessMu.Lock()
	ch.sessions[row.ID] = struct{}{}
	ch.sessMu.Unlock()
	_ = mir
	return nil
}

func derefU64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

// reconcileExited transitions a central row using node-reported truth —
// receipt/transition time is central's database truth; node exit time is
// diagnostic evidence.
func (m *Manager) reconcileExited(ctx context.Context, row gen.ListNodeTargetSessionsRow, t ncontrol.Tombstone) error {
	state, hasCode := exitMapping(t.Outcome, t.CodePresent, t.Code)
	var code sql.NullInt64
	if hasCode {
		code = sql.NullInt64{Int64: int64(*t.Code), Valid: true}
	}
	return m.finishNodeSession(ctx, row.ID, state, code)
}

// exitMapping is the fixed central lifecycle mapping: natural exit 0 →
// done, natural nonzero/unavailable → error, terminated → ended,
// host_lost → error with NULL.
func exitMapping(outcome string, codePresent bool, code *int) (string, bool) {
	switch outcome {
	case "exit":
		if codePresent && code != nil && *code == 0 {
			return "done", true
		}
		return "error", codePresent && code != nil
	case "terminated":
		return "ended", false
	default: // host_lost
		return "error", false
	}
}

// reconcileAbsent applies the absent-from-inventory evidence rules.
func (m *Manager) reconcileAbsent(ctx context.Context, row gen.ListNodeTargetSessionsRow, ch *channel, genDead map[string]string, bootID string) {
	// still-starting rows with an uncertain spawn in flight follow the
	// narrow retry rule — they are not terminal-errored merely for absence
	if row.State == "starting" {
		return
	}
	reason := "node session truth lost"
	if row.GenerationKey != "" {
		if _, dead := genDead[row.GenerationKey]; dead {
			reason = "node host lost"
		}
	}
	// boot change without generation evidence is the reboot class
	if bootID != "" && row.GenerationKey == "" {
		reason = "node host rebooted"
	}
	if err := m.finishNodeSession(ctx, row.ID, "error", sql.NullInt64{}); err != nil {
		slog.Warn("absent reconciliation write failed", "session", row.ID, "err", err)
		return
	}
	slog.Info("node session reconciled absent", "session", row.ID, "evidence", reason)
	m.emitEvent("session.exited", map[string]any{"session_id": row.ID})
}

// finishNodeSession transitions one row to terminal node truth.
func (m *Manager) finishNodeSession(ctx context.Context, sessionID, state string, code sql.NullInt64) error {
	// reuse the central terminal transition — sessions rows are shared
	// truth regardless of target kind
	err := m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
		State:    state,
		ExitCode: code,
		ID:       sessionID,
	})
	m.finalizeMirror(sessionID, nil)
	return err
}

// resumeSession sends the mandatory per-live-session stream_resume —
// cursor from central mirror truth, a fresh input epoch, and the mirror
// grant in one atomic boundary.
func (m *Manager) resumeSession(ctx context.Context, ch *channel, inv ncontrol.InventorySession) error {
	mir := m.ensureMirror(inv.SessionID, ch.nodeID)
	_, next, has := mir.Positions()

	var cursor *uint64
	epoch, err := m.nextEpochFor(inv.SessionID)
	if err != nil {
		return err
	}
	// one durable write combining central's allocation with the inventory
	// evidence it supersedes: high-water resets at the epoch boundary
	// (nothing sent in the new epoch yet), final/evicted positions are
	// node evidence about PRIOR epochs and remain valid.
	var evicted sql.NullInt64
	if inv.InputFinalEvictedThrough != nil {
		evicted = sql.NullInt64{Int64: int64(*inv.InputFinalEvictedThrough), Valid: true}
	}
	finalThrough := int64(0)
	for _, fin := range inv.InputFinal {
		if int64(fin.Epoch) > finalThrough {
			finalThrough = int64(fin.Epoch)
		}
	}
	if err := m.q.UpdateSessionNodeTruth(ctx, gen.UpdateSessionNodeTruthParams{
		ProcessTruthAt:      sql.NullString{String: m.now().UTC().Format(time.RFC3339), Valid: true},
		GenerationKey:       inv.Generation,
		GenerationInstance:  inv.Instance,
		InputEpoch:          int64(epoch),
		InputHighwater:      0,
		InputFinalThrough:   finalThrough,
		InputEvictedThrough: evicted,
		ID:                  inv.SessionID,
	}); err != nil {
		return fmt.Errorf("epoch persistence before resume: %w", err)
	}
	if has {
		c := next
		cursor = &c
		// a cursor below the node's base_seq means loss — the node
		// reports it; central never pretends the bytes exist
		if next < inv.BaseSeq {
			// cursor is still what we have — node will stream_loss
		}
		if next > inv.NextSeq {
			return fmt.Errorf("mirror claims output beyond node's next_seq — corruption")
		}
		mir.openEpoch(epoch)
	} else {
		// cold central start: no trusted cursor — snapshot-first repair
		mir.coldStart(inv.BaseSeq)
		mir.openEpoch(epoch)
	}
	grant := next + uint64(m.cfg.NodeOutputCreditKB*1024)
	if cursor == nil {
		grant = inv.NextSeq + uint64(m.cfg.NodeOutputCreditKB*1024)
	}
	if err := ch.writeControl(ctx, &ncontrol.StreamResume{
		Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TStreamResume},
		SessionID:  inv.SessionID,
		Cursor:     cursor,
		GrantUpto:  grant,
		Snapshot:   cursor == nil,
		InputEpoch: epoch,
	}); err != nil {
		return err
	}
	// input-gap truth: reconciliation evidence decides whether attached
	// browsers hear a bounded uncertainty warning. A fully applied final
	// epoch is silence — never a cried-wolf notice.
	m.adviseInputGap(mir, inv)
	// resize reconciliation (§15): desired dimensions re-asserted after
	// every channel reconciliation even if central believes they were
	// already sent — a partition may have dropped the earlier frame, and
	// idempotent no-op resends are harmless. In-memory intent is the
	// primary source; a cold central start falls back to the durable
	// row dimensions, which are the last browser-asserted truth.
	cols, rows, has := mir.DesiredDimensions()
	if !has {
		if row, err := m.q.GetSession(ctx, inv.SessionID); err == nil {
			cols, rows, has = int(row.Cols), int(row.Rows), row.Cols > 0 && row.Rows > 0
		}
	}
	if has {
		// always re-assert — the spec's "even if already sent" rule
		if err := ch.writeControl(ctx, &ncontrol.Resize{
			Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TResize},
			SessionID: inv.SessionID,
			Cols:      cols,
			Rows:      rows,
		}); err != nil {
			return fmt.Errorf("resize re-assertion: %w", err)
		}
	}
	return nil
}

// adviseInputGap renders the registered post-reconnect uncertainty
// notice from inventory evidence. Reason classes are the closed
// vocabulary — exact positions when transport finalization is provable,
// degraded classes when evidence itself is incomplete.
func (m *Manager) adviseInputGap(mir *Mirror, inv ncontrol.InventorySession) {
	truth, err := m.q.GetSessionNodeTruth(context.Background(), inv.SessionID)
	if err != nil {
		return
	}
	lastEpoch := uint64(truth.InputEpoch)
	if lastEpoch == 0 {
		return
	}
	highWater := uint64(truth.InputHighwater)
	if highWater == 0 {
		return // central never sent input in the epoch — no uncertainty
	}

	// eviction covering the central epoch degrades the class — exact
	// positions are unknowable, never guessed
	if inv.InputFinalEvictedThrough != nil && *inv.InputFinalEvictedThrough >= lastEpoch {
		mir.AdviseInputGap(nil, nil, nil, nil, m.cfg.NodeInputWindowFrames, "host_evidence_loss")
		return
	}
	// find the finalized evidence for central's last epoch
	for _, fin := range inv.InputFinal {
		if fin.Epoch != lastEpoch {
			continue
		}
		if fin.Seen <= fin.Applied {
			return // fully applied — no warning, by contract
		}
		seen, applied, hw := fin.Seen, fin.Applied, highWater
		uncertain := int(fin.Seen - fin.Applied)
		if uncertain > m.cfg.NodeInputWindowFrames {
			uncertain = m.cfg.NodeInputWindowFrames
		}
		mir.AdviseInputGap(&lastEpoch, &seen, &applied, &hw, uncertain, "transport_finalization")
		return
	}
	// epoch absent from final evidence while the node reports a NEWER
	// open epoch or final entries beyond it: the evidence chain is
	// incomplete — bounded-coarse uncertainty, not exact positions
	if inv.InputEpoch != nil && *inv.InputEpoch > lastEpoch {
		hw := highWater
		mir.AdviseInputGap(&lastEpoch, nil, nil, &hw, m.cfg.NodeInputWindowFrames, "central_state_loss")
	}
}

// nextEpochFor allocates the next input epoch for a session — monotonic
// per session across channel incarnations.
func (m *Manager) nextEpochFor(sessionID string) (uint64, error) {
	// epochs derive from the durable high-water so a central restart never
	// reuses an epoch the node may still hold evidence for. A durable-read
	// failure must not invent an epoch: any invented value can collide with
	// evidence the node still holds, and epoch reuse corrupts input truth —
	// the spawn/resume fails honestly instead.
	truth, err := m.q.GetSessionNodeTruth(context.Background(), sessionID)
	if err != nil {
		return 0, fmt.Errorf("input epoch truth unreadable: %w", err)
	}
	next := uint64(truth.InputEpoch) + 1
	if next == 0 {
		next = 1
	}
	return next, nil
}

// ensureMirror returns or creates the session mirror.
func (m *Manager) ensureMirror(sessionID, nodeID string) *Mirror {
	m.mirrorsMu.Lock()
	defer m.mirrorsMu.Unlock()
	if mir, ok := m.mirrors[sessionID]; ok {
		return mir
	}
	mir := newMirror(sessionID, nodeID, m.cfg.SessionBufferKB*1024)
	m.mirrors[sessionID] = mir
	return mir
}

// --- steady-state frame truth ---

func (m *Manager) streamState(ctx context.Context, ch *channel, f *ncontrol.StreamState) error {
	mir := m.MirrorFor(f.SessionID)
	if mir == nil {
		return nil // session unknown/terminal — truth already reconciled
	}
	// snapshot truth: a non-null id promises the exact frame follows in
	// order — the checkpoint barrier lands when that binary frame arrives,
	// because its ordered position IS the frontier. A capture failure has
	// no in-stream marker, so the checkpoint is an immediate explicit
	// unknown-screen reset anchored at the reported frontier; pre-frontier
	// bytes are omitted (discarded as stale below the re-anchored
	// continuity), never a fabricated byte-suffix screen.
	if f.SnapshotID != nil && *f.SnapshotID != "" {
		mir.setPendingCheckpoint(*f.SnapshotID, itemCheckpoint, nil, nil, "central restart checkpoint — screen repaired from host snapshot")
	} else if f.SnapshotErr != nil && *f.SnapshotErr != "" {
		mir.appendBarrier(itemCheckpoint, nil, nil, f.NextSeq, nil, f.SnapshotErr, "snapshot unavailable")
		mir.resetContinuity(f.NextSeq)
	}
	var evicted sql.NullInt64
	if f.InputFinalEvictedThrough != nil {
		evicted = sql.NullInt64{Int64: int64(*f.InputFinalEvictedThrough), Valid: true}
	}
	finalThrough := int64(0)
	for _, fin := range f.InputFinal {
		if int64(fin.Epoch) > finalThrough {
			finalThrough = int64(fin.Epoch)
		}
	}
	// narrow evidence write: final/evicted positions are node evidence —
	// the durable epoch allocation (central monotonic truth) and the
	// input high-water (central-send truth) are never written from
	// node-reported positions; conflating them is a regression vector
	// and hides uncertainty respectively.
	if err := m.q.UpdateSessionInputEvidence(ctx, gen.UpdateSessionInputEvidenceParams{
		InputFinalThrough:   finalThrough,
		InputEvictedThrough: evicted,
		ID:                  f.SessionID,
	}); err != nil {
		slog.Warn("stream_state evidence write failed", "session", f.SessionID, "err", err)
	}
	// acknowledge finalized epochs only after the durable write above
	if len(f.InputFinal) > 0 {
		return ch.writeControl(ctx, &ncontrol.InputFinalAck{
			Envelope:     ncontrol.Envelope{V: 1, Type: ncontrol.TInputFinalAck},
			SessionID:    f.SessionID,
			ThroughEpoch: uint64(finalThrough),
		})
	}
	return nil
}

func (m *Manager) streamLoss(ctx context.Context, ch *channel, f *ncontrol.StreamLoss) error {
	mir := m.MirrorFor(f.SessionID)
	if mir == nil {
		return nil
	}
	from, to := f.LostFrom, f.LostTo
	if f.SnapshotID != nil && *f.SnapshotID != "" {
		// the barrier lands when the ordered snapshot binary arrives: the
		// cache is populated before any client hears the snapshot exists
		// (§15's cache-before-emit rule), and the position is identical —
		// pre-frontier bytes are discarded below the re-anchored
		// continuity either way, so nothing intervenes
		mir.setPendingCheckpoint(*f.SnapshotID, itemLoss, &from, &to,
			"output bytes lost before node ring retention")
	} else {
		mir.appendBarrier(itemLoss, &from, &to, f.RepairSeq, nil, f.SnapshotErr,
			"output bytes lost before node ring retention")
	}
	mir.resetContinuity(f.RepairSeq)
	// Credit reissue at the new frontier is mandatory, not optional
	// (§15): the mirror's cursor just jumped past the loss, and the
	// outstanding grant was computed from the stale cursor — after a
	// long partition every byte the relay could send sits beyond it.
	// Renewal only fires on received output and no output can arrive
	// inside the dead frontier, so without this grant the stream is
	// frozen on a perfectly healthy channel. The frontier is monotonic
	// by construction: repair_seq is production-side truth ahead of
	// every consumption position the mirror has ever held.
	ch.maybeGrant(f.RepairSeq+uint64(m.cfg.NodeOutputCreditKB*1024), f.SessionID)
	return nil
}

func (m *Manager) inputAck(ch *channel, f *ncontrol.InputAck) {
	if mir := m.MirrorFor(f.SessionID); mir != nil {
		mir.applyInputAck(f.Epoch, f.AppliedSeq)
	}
}

func (m *Manager) outputBytes(ch *channel, hdr *ncontrol.BinaryHeader, payload []byte) error {
	mir := m.MirrorFor(hdr.SessionID)
	if mir == nil {
		return nil // unknown/terminal session — bytes have no consumer
	}
	if err := mir.acceptOutput(hdr.Seq, payload); err != nil {
		return err // continuity corruption — protocol error up the stack
	}
	// credit renewal: as the mirror consumes, keep the grant frontier one
	// window ahead of the consumption cursor — lack of credit never
	// blocks the PTY, it only stops mirroring. next is monotonic within
	// the incarnation, so renewals satisfy the mirror's high-water rule
	// by construction.
	_, next, _ := mir.Positions()
	ch.maybeGrant(next+uint64(m.cfg.NodeOutputCreditKB*1024), hdr.SessionID)
	return nil
}

// maybeGrant renews output credit — monotonic per mirror incarnation.
func (ch *channel) maybeGrant(grantFloor uint64, sessionID string) {
	// simple renewal discipline: always grant the fresh floor; the write
	// is cheap relative to the mirrored bytes it authorizes
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ch.writeControl(ctx, &ncontrol.OutputGrant{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TOutputGrant},
		SessionID: sessionID,
		GrantUpto: grantFloor,
	})
}

func (m *Manager) snapshotBytes(ctx context.Context, ch *channel, hdr *ncontrol.BinaryHeader, payload []byte) error {
	mir := m.MirrorFor(hdr.SessionID)
	if mir == nil {
		return nil
	}
	if hdr.SnapshotID == "" {
		return fmt.Errorf("snapshot without snapshot_id")
	}
	// wire/cache/serve contract: the machine channel carries gzip-
	// compressed grids (bandwidth AND memory — the cache retains the
	// compressed form); the operator route serves the uncompressed
	// screen-grid.v1 document. Ingest validates by decompressing once
	// under the streaming cap — a bomb/invalid payload is a protocol
	// error here, never a cached surprise at serve time.
	gzipped := hdr.Encoding == "screen-grid.v1+gzip"
	if hdr.Encoding != "" && !gzipped && hdr.Encoding != "screen-grid.v1" {
		return fmt.Errorf("snapshot encoding %q unknown", hdr.Encoding)
	}
	plainLen := len(payload)
	if gzipped {
		plain, err := gridv1.Decompress(payload, m.cfg.NodeSnapshotMaxKB*1024)
		if err != nil {
			return fmt.Errorf("snapshot decompression at ingest: %w", err)
		}
		plainLen = len(plain)
	} else if len(payload) > m.cfg.NodeSnapshotMaxKB*1024 {
		return fmt.Errorf("uncompressed snapshot exceeds cap")
	}
	if err := mir.cacheSnapshotWire(hdr.SnapshotID, payload, gzipped, plainLen); err != nil {
		return err
	}
	// a cold-start checkpoint resolves exactly here: the snapshot's
	// ordered position is the frontier — every pre-frontier byte is
	// already mirrored, no post-frontier byte has arrived. The barrier
	// therefore lands in the one truthful position in the client-facing
	// sequence. Loss-path barriers already exist from stream_loss and
	// never pend here, so this fires exactly once per cold checkpoint.
	if pb := mir.consumePendingCheckpoint(hdr.SnapshotID); pb != nil {
		sid := hdr.SnapshotID
		mir.appendBarrier(pb.kind, pb.lostFrom, pb.lostTo, hdr.Seq, &sid, nil, pb.reason)
	}
	return nil
}

func (m *Manager) operationError(ctx context.Context, ch *channel, f *ncontrol.Error) error {
	slog.Warn("node operation error", "node", ch.nodeID, "code", f.Code, "session", f.SessionID, "op", f.OpID)
	return nil
}

// channelClosedTruth runs at channel death: input epochs close without
// replay, sessions keep last truth while reachability degrades — the
// unknown-grace machinery marks truth when reconnection doesn't arrive.
func (m *Manager) channelClosedTruth(ch *channel) {
	// one reachability emit per channel close — independent of how many
	// sessions the channel carried (including zero: reachability is node
	// truth, not session truth)
	m.emitEvent("node.connection", map[string]any{
		"node_id": ch.nodeID, "state": "offline", "reason": "transport_loss",
	})
}

// finalizeMirror marks terminal truth and persists the honest post-
// frontier artifact — finished node sessions keep exactly the contiguous
// tail that was true at the end, never a concatenation across loss.
func (m *Manager) finalizeMirror(sessionID string, code *int) {
	mir := m.MirrorFor(sessionID)
	if mir == nil {
		return
	}
	mir.markExited(code)
	if m.cfg.DataDir != "" {
		path := filepath.Join(m.cfg.DataDir, "scrollback", sessionID)
		if err := mir.FlushPostFrontier(path); err != nil {
			slog.Warn("node scrollback persist failed", "session", sessionID, "err", err)
		}
	}
}

// RegisterMirror wires a freshly spawned session's mirror before the
// spawn frame dispatches — output can arrive immediately after acceptance.
func (m *Manager) RegisterMirror(sessionID, nodeID string) *Mirror {
	return m.ensureMirror(sessionID, nodeID)
}

// DropMirror evicts a session mirror — terminal/force-forget paths.
func (m *Manager) DropMirror(sessionID string) {
	m.mirrorsMu.Lock()
	if mir, ok := m.mirrors[sessionID]; ok {
		mir.close()
		delete(m.mirrors, sessionID)
	}
	m.mirrorsMu.Unlock()
}
