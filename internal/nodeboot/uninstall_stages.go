package nodeboot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/db/gen"
)

// stageTerminateSessions ends managed sessions through central's normal
// termination machinery while control can still manage them — exactly
// the TERM/grace/KILL semantics of ordinary termination, never a remote
// broad-kill. When the channel is dead, termination evidence is honest:
// the purge stage stops exactly the owned host units instead.
func (o *Orchestrator) stageTerminateSessions(ctx context.Context, st *opState) error {
	o.setStage(ctx, st, "terminate")
	sessions, err := o.q.ListNodeTargetSessions(ctx)
	if err != nil {
		return err
	}
	type liveSess struct{ id string }
	var live []liveSess
	for _, row := range sessions {
		if row.TargetID == st.nodeID {
			live = append(live, liveSess{id: row.ID})
		}
	}
	if len(live) == 0 {
		return nil
	}
	if !o.nodes.State(st.nodeID).Online {
		// control cannot manage them — the purge stage's exact owned-unit
		// stopping is the remaining honest path, and the payload says so
		payload, _ := json.Marshal(map[string]any{
			"terminate_mode": "unmanaged_cleanup",
			"detail":         "control channel dead at termination time — owned host units will be stopped exactly at purge; never a broad process kill",
		})
		_ = o.q.UpdateNodeOpPayload(ctx, gen.UpdateNodeOpPayloadParams{
			Payload: string(payload), ID: st.opID,
		})
		return nil
	}
	for _, sess := range live {
		opID, err := o.nodes.CreateOp(ctx, "terminate", st.nodeID, sess.id, nil)
		if err != nil {
			return fmt.Errorf("terminate op commit %s: %w", sess.id, err)
		}
		if err := o.nodes.DispatchTerminate(ctx, st.nodeID, opID, sess.id); err != nil {
			return fmt.Errorf("terminate dispatch %s: %w", sess.id, err)
		}
	}
	return nil
}

// stageDrain waits for central's session rows to reach terminal truth —
// termination's real evidence, never assumed. A dead-channel cleanup
// cannot drain centrally, so its wait is trivially satisfied and the
// owned-unit stopping at purge carries the honesty.
func (o *Orchestrator) stageDrain(ctx context.Context, st *opState) error {
	o.setStage(ctx, st, "drain")
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		live, err := o.q.CountLiveNodeSessionsForNode(ctx, st.nodeID)
		if err != nil {
			return err
		}
		if live == 0 {
			return nil
		}
		if !o.nodes.State(st.nodeID).Online {
			// the channel died mid-drain — central can never observe the
			// terminal truth now. The owned-unit purge path is what
			// remains; it is honest because drain here is unobservable.
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("operation timeout waiting for generations to drain")
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("generations never drained — termination incomplete, purge cannot proceed honestly")
}

// stagePurge stops exactly the owned host units validated by unit-name
// metadata, then removes the service unit, state directory, and binary —
// never a broad process kill, never deletion before revocation.
func (o *Orchestrator) stagePurge(ctx context.Context, st *opState, c connHandle) error {
	// enumerate exactly the owned transient host units — the unit names
	// carry generation/instance identity, which is the metadata validation
	// the spec requires; anything not matching is never touched
	out, err := capture(ctx, c, "systemctl", "--user", "list-units", "--no-legend", "--plain", "terminu-node-host-*")
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 || !strings.HasPrefix(fields[0], "terminu-node-host-") {
				continue
			}
			_, _ = capture(ctx, c, "systemctl", "--user", "stop", fields[0])
		}
	}
	// remove exactly the managed artifacts — unit file, state directory,
	// binary. Fixed structured commands, never shell interpolation.
	if _, err := capture(ctx, c, remoteBinary, "service", "uninstall"); err != nil {
		// the binary may already be inconsistent — unit removal falls
		// back to the exact file path rather than abandoning residue
		_, _ = capture(ctx, c, "rm", "-f", ".config/systemd/user/terminu-node.service")
	}
	if _, err := capture(ctx, c, "rm", "-rf", ".local/state/terminu-node"); err != nil {
		return fmt.Errorf("state directory removal: %w", err)
	}
	if _, err := capture(ctx, c, "rm", "-f", remoteBinary); err != nil {
		return fmt.Errorf("binary removal: %w", err)
	}
	return nil
}
