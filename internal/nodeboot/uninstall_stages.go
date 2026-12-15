package nodeboot

import (
	"context"
	"fmt"
	"strings"
	"time"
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
		o.mergePayload(ctx, st.opID, map[string]any{
			"terminate_mode": "unmanaged_cleanup",
			"detail":         "control channel dead at termination time — owned host units will be stopped exactly at purge; never a broad process kill",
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
	deadline := time.Now().Add(o.drainTimeout())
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
// never a broad process kill, never deletion before revocation. Host-unit
// stopping is load-bearing, not best-effort: when the drain passed
// trivially on a dead channel it is the ONLY remaining termination path,
// so enumeration failure, stop failure, or post-stop survivors all fail
// the operation — a purge that cannot prove orphan absence must never
// report success.
func (o *Orchestrator) stagePurge(ctx context.Context, st *opState, c connHandle) error {
	hostUnits := func() ([]string, error) {
		out, err := capture(ctx, c, "systemctl", "--user", "list-units", "--no-legend", "--plain", "terminu-node-host-*")
		if err != nil {
			return nil, err
		}
		var units []string
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) > 0 && strings.HasPrefix(fields[0], "terminu-node-host-") {
				units = append(units, fields[0])
			}
		}
		return units, nil
	}
	units, err := hostUnits()
	if err != nil {
		// without enumeration there is no proof of orphan absence — on a
		// genuinely systemd-less machine this consistently refuses, which
		// is the honest answer: dead-channel residue there requires manual
		// operator cleanup, never a blind success claim
		return fmt.Errorf("host-unit enumeration failed — cannot prove orphaned sessions absent; investigate or clean residue manually: %w", err)
	}
	stopped := []string{}
	failures := []string{}
	for _, unit := range units {
		if _, serr := capture(ctx, c, "systemctl", "--user", "stop", unit); serr != nil {
			failures = append(failures, unit)
		} else {
			stopped = append(stopped, unit)
		}
	}
	// the terminal evidence is re-enumeration, not stop-command success —
	// a surviving unit is proof of orphaned session management regardless
	// of what the stop reported
	survivors, verr := hostUnits()
	if verr != nil {
		return fmt.Errorf("post-stop enumeration failed — cannot prove orphans absent: %w", verr)
	}
	if len(survivors) > 0 {
		return fmt.Errorf("host units survive purge stopping (%s) — session management would be orphaned; refusing deletion", strings.Join(survivors, ", "))
	}
	if len(failures) > 0 {
		return fmt.Errorf("host-unit stop failures (%s) — cannot prove termination; refusing deletion", strings.Join(failures, ", "))
	}
	if len(stopped) > 0 {
		// durable evidence: exactly which owned units purge terminated
		o.mergePayload(ctx, st.opID, map[string]any{
			"purge_stopped_units": stopped,
			"detail":              "owned host units stopped and verified absent before deletion",
		})
	}
	// remove exactly the managed artifacts — unit file, state directory,
	// binary. Fixed structured commands, never shell interpolation.
	if _, err := capture(ctx, c, remoteBinary, "service", "uninstall"); err != nil {
		// the binary may already be inconsistent — unit removal falls
		// back to the exact file path rather than abandoning residue, and
		// fallback failure is fatal: silent residue is never acceptable
		if _, rerr := capture(ctx, c, "rm", "-f", ".config/systemd/user/terminu-node.service"); rerr != nil {
			return fmt.Errorf("unit removal failed (%v) and the exact-path fallback failed: %w", err, rerr)
		}
		// the unit file is gone but systemd may still have it loaded —
		// daemon-reload makes the removal real; failure is fatal because
		// a loaded unit can resurrect the installation at login
		if _, derr := capture(ctx, c, "systemctl", "--user", "daemon-reload"); derr != nil {
			return fmt.Errorf("unit file removed but daemon-reload failed — systemd may resurrect the service: %w", derr)
		}
	}
	if _, err := capture(ctx, c, "rm", "-rf", ".local/state/terminu-node"); err != nil {
		return fmt.Errorf("state directory removal: %w", err)
	}
	if _, err := capture(ctx, c, "rm", "-f", remoteBinary); err != nil {
		return fmt.Errorf("binary removal: %w", err)
	}
	return nil
}
