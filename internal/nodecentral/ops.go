// Brokered lifecycle operations: spawn dispatch, termination, exit truth,
// and the node_ops state machine for spawn/terminate kinds. Assisted
// lifecycle kinds (bootstrap/upgrade/uninstall) are the 7.08 management
// surface — the row vocabulary exists now, the machinery lands there.
package nodecentral

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// SpawnParams is central's validated brokered spawn intent — already
// resolved structured argv, never shell re-splitting.
type SpawnParams struct {
	OpID      string
	SessionID string
	NodeID    string
	Shell     string
	Argv      []string
	Env       map[string]string
	Cwd       string
	Cols      int
	Rows      int
	BoundTool string
}

// DispatchSpawn validates channel truth then sends the spawn frame —
// the idempotent op/session identity pair carries the brokered intent.
// The mirror must exist before dispatch because output can arrive
// immediately after acceptance.
func (m *Manager) DispatchSpawn(ctx context.Context, p SpawnParams) error {
	ch := m.onlineChannel(p.NodeID)
	if ch == nil {
		return ErrChannelOffline
	}
	m.RegisterMirror(p.SessionID, p.NodeID)
	mir := m.MirrorFor(p.SessionID)
	mir.SetDesiredDimensions(p.Cols, p.Rows)
	epoch, err := m.nextEpochFor(p.SessionID)
	if err != nil {
		return err
	}
	if err := m.q.UpdateSessionInputEpoch(ctx, gen.UpdateSessionInputEpochParams{
		InputEpoch: int64(epoch), ID: p.SessionID,
	}); err != nil {
		return fmt.Errorf("epoch persistence before spawn: %w", err)
	}
	mir.openEpoch(epoch)

	grant := uint64(m.cfg.NodeOutputCreditKB * 1024)
	frame := &ncontrol.Spawn{
		Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TSpawn},
		OpID:       p.OpID,
		SessionID:  p.SessionID,
		Shell:      p.Shell,
		Argv:       p.Argv,
		Env:        p.Env,
		Cwd:        p.Cwd,
		Cols:       p.Cols,
		Rows:       p.Rows,
		BoundTool:  p.BoundTool,
		InputEpoch: epoch,
		Output: ncontrol.SpawnOutput{
			Cursor:    0,
			GrantUpto: grant,
			BufferKB:  m.cfg.SessionBufferKB,
		},
		Detection: ncontrol.SpawnDetection{
			QuiescenceMS:   m.cfg.QuiescenceMS,
			ScanBottomRows: m.cfg.ScanBottomRows,
		},
	}
	if err := ch.writeControl(ctx, frame); err != nil {
		return fmt.Errorf("spawn dispatch: %w", err)
	}
	ch.sessMu.Lock()
	ch.sessions[p.SessionID] = struct{}{}
	ch.sessMu.Unlock()
	return nil
}

// spawnResult is spawn truth from the node — the operation closes and
// the session row leaves starting, or fails honestly.
func (m *Manager) spawnResult(ctx context.Context, ch *channel, f *ncontrol.SpawnResult) error {
	if f.OpID != "" {
		state := "succeeded"
		stage := "spawned"
		if f.Outcome == "failed" {
			state = "failed"
			stage = "dispatch"
		}
		m.closeOp(ctx, f.OpID, state, stage, derefStr(f.ErrorClass))
	}
	if f.Outcome == "spawned" {
		now := m.now().UTC().Format(time.RFC3339)
		// narrow-write discipline: generation/process truth only — the
		// full projection write would clobber the durable input epoch
		// allocated at dispatch with zero-value params (the epoch is
		// central's allocation, never node-reported truth)
		if err := m.q.UpdateSessionGenerationTruth(ctx, gen.UpdateSessionGenerationTruthParams{
			ProcessTruthAt:     sql.NullString{String: now, Valid: true},
			GenerationKey:      f.Generation,
			GenerationInstance: f.Instance,
			ID:                 f.SessionID,
		}); err != nil {
			slog.Warn("spawn projection write failed", "session", f.SessionID, "err", err)
		}
		// session leaves starting → working-ish live truth; detection
		// refinement rides 7.06 node-local evaluation
		if _, err := m.q.UpdateSessionStateLive(ctx, gen.UpdateSessionStateLiveParams{
			State: "working",
			ID:    f.SessionID,
		}); err != nil {
			slog.Warn("spawn state write failed", "session", f.SessionID, "err", err)
		}
		m.emitEvent("session.changed", map[string]any{"session_id": f.SessionID})
		return nil
	}
	// spawn failure: the row transitions terminal with the honest class
	class := derefStr(f.ErrorClass)
	slog.Warn("node spawn failed", "session", f.SessionID, "class", class)
	if err := m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
		State: "error",
		ID:    f.SessionID,
	}); err != nil {
		slog.Warn("spawn-failure terminal write failed", "session", f.SessionID, "err", err)
	}
	m.DropMirror(f.SessionID)
	m.emitEvent("session.exited", map[string]any{"session_id": f.SessionID})
	return nil
}

// DispatchTerminate sends termination intent — idempotent at the session
// level; op_ack is acceptance, never exit truth.
func (m *Manager) DispatchTerminate(ctx context.Context, nodeID, opID, sessionID string) error {
	ch := m.onlineChannel(nodeID)
	if ch == nil {
		return ErrChannelOffline
	}
	return ch.writeControl(ctx, &ncontrol.Terminate{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TTerminate},
		OpID:      opID,
		SessionID: sessionID,
	})
}

// opAck is termination acceptance truth. A negative already_exited class
// is reconciliation evidence closing the op superseded — not a transport
// failure.
func (m *Manager) opAck(ctx context.Context, ch *channel, f *ncontrol.OpAck) error {
	if f.Accepted {
		m.closeOp(ctx, f.OpID, "running", "terminate_signaled", "")
		return nil
	}
	if f.ErrorClass != nil && *f.ErrorClass == "already_exited" {
		m.closeOp(ctx, f.OpID, "superseded", "reconciled", *f.ErrorClass)
		return nil
	}
	m.closeOp(ctx, f.OpID, "failed", "terminate_signaled", derefStr(f.ErrorClass))
	return nil
}

// exitFrame is process-death truth — the fixed central lifecycle mapping
// applies; final positions are recorded for replay honesty.
func (m *Manager) exitFrame(ctx context.Context, ch *channel, f *ncontrol.Exit) error {
	state, hasCode := exitMapping(f.Outcome, f.CodePresent, f.Code)
	var code sql.NullInt64
	if hasCode && f.Code != nil {
		code = sql.NullInt64{Int64: int64(*f.Code), Valid: true}
	}
	if err := m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
		State:    state,
		ExitCode: code,
		ID:       f.SessionID,
	}); err != nil {
		slog.Warn("exit transition write failed", "session", f.SessionID, "err", err)
	}
	m.finalizeMirror(f.SessionID, f.Code)
	m.emitEvent("session.exited", map[string]any{"session_id": f.SessionID})
	// terminal operations depending on exit truth close now
	ops, err := m.q.ListNodeOpsBySession(ctx, sql.NullString{String: f.SessionID, Valid: true})
	if err == nil {
		for _, op := range ops {
			if op.State == "running" && op.Kind == "terminate" {
				m.closeOp(ctx, op.ID, "succeeded", "reconciled", "")
			}
		}
	}
	return nil
}

// hostStatus is generation-scoped lifecycle evidence — operational health,
// never per-session exit truth. dead_crashed/dead_on_older_boot against
// sessions central believes live is the group-failure boundary.
func (m *Manager) hostStatus(ctx context.Context, ch *channel, f *ncontrol.HostStatus) error {
	if f.Lifecycle != "dead_crashed" && f.Lifecycle != "dead_on_older_boot" {
		return nil
	}
	// sessions on the dead generation error with host-lost evidence
	rows, err := m.q.ListNodeTargetSessions(ctx)
	if err != nil {
		return nil
	}
	for _, row := range rows {
		if row.TargetID != ch.nodeID || row.GenerationKey != f.Generation {
			continue
		}
		if row.GenerationInstance != "" && f.Instance != "" && row.GenerationInstance != f.Instance {
			continue // rollback recreation — the key alone is never evidence
		}
		if row.State == "done" || row.State == "error" || row.State == "ended" {
			continue
		}
		if err := m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
			State: "error",
			ID:    row.ID,
		}); err == nil {
			m.finalizeMirror(row.ID, nil)
			m.emitEvent("session.exited", map[string]any{"session_id": row.ID})
		}
	}
	return nil
}

// closeOp writes the operation's terminal/advanced state — idempotent,
// never duplicating transitions.
func (m *Manager) closeOp(ctx context.Context, opID, state, stage, failureClass string) {
	if opID == "" {
		return
	}
	if _, err := m.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
		State:        state,
		FailureClass: failureClass,
		ID:           opID,
	}); err != nil {
		_ = stage // stage advances separately through AdvanceNodeOpStage
		slog.Warn("op close write failed", "op", opID, "err", err)
		return
	}
	m.emitEvent("node.operation", map[string]any{
		"op_id": opID, "state": state, "stage": stage,
	})
}

// CreateOp commits the durable operation row before dispatch — the
// write-first discipline: a queued response never precedes the row.
func (m *Manager) CreateOp(ctx context.Context, kind, nodeID, sessionID string, payload any) (string, error) {
	opID := newID("op_")
	buf, _ := json.Marshal(payload)
	_, err := m.q.CreateNodeOp(ctx, gen.CreateNodeOpParams{
		ID:        opID,
		Kind:      kind,
		State:     "queued",
		NodeID:    sql.NullString{String: nodeID, Valid: nodeID != ""},
		SessionID: sql.NullString{String: sessionID, Valid: sessionID != ""},
		Stage:     "queued",
		Payload:   string(buf),
	})
	if err != nil {
		return "", fmt.Errorf("op row commit: %w", err)
	}
	return opID, nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
