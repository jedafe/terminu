package nodeboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/15-remote-node-daemon.md — SSH-assisted uninstall.
// Disable stops/disables the user service with the surviving-PTY fact
// explicit; purge terminates managed sessions while control can still
// manage them, drains, disables, revokes central trust BEFORE credential
// deletion, then removes exactly the owned units/files. Revocation is
// the deliberate trust-retirement point of no return — if its write
// fails, purge aborts before any credential deletion.

// UninstallRequest is the validated operator intent.
type UninstallRequest struct {
	NodeID            string
	SSHProfileID      int64  `json:"ssh_profile_id"`
	Mode              string `json:"mode"` // disable | purge
	TerminateSessions bool   `json:"terminate_sessions"`
	Actor             *auth.Principal
}

// UnsafePurgeRefusal is the catalogued node_uninstall_unsafe refusal —
// live or process-owning generations remain without the explicit
// termination choice; there is no purge-but-leave path.
type UnsafePurgeRefusal struct{ Live int64 }

func (e UnsafePurgeRefusal) Error() string {
	return fmt.Sprintf("purge refused: %d live session-owning generations remain — deleting control/state would make them permanently unmanaged; pass terminate_sessions only with explicit termination accepted", e.Live)
}

// Uninstall validates intent, commits the durable operation, and launches
// asynchronous execution — the response is the op id, never a claim of
// remote removal.
func (o *Orchestrator) Uninstall(ctx context.Context, req UninstallRequest) (string, error) {
	if req.Mode != "disable" && req.Mode != "purge" {
		return "", fmt.Errorf("mode must be exactly disable or purge")
	}
	// existence is validated — a purge against a phantom node id must
	// fail here, not mid-operation
	if _, err := o.q.GetNode(ctx, req.NodeID); err != nil {
		return "", fmt.Errorf("node: %w", err)
	}
	prof, err := o.q.GetSSHProfile(ctx, req.SSHProfileID)
	if err != nil {
		return "", fmt.Errorf("ssh profile: %w", err)
	}
	hostKeyFP, err := o.trustedFingerprint(ctx, prof.Host, int(prof.Port))
	if err != nil {
		return "", err
	}
	// validation-time safety gate: central's live-session truth is the
	// synchronous refusal boundary — preflight re-verifies remotely
	if req.Mode == "purge" {
		live, err := o.q.CountLiveNodeSessionsForNode(ctx, req.NodeID)
		if err != nil {
			return "", err
		}
		if live > 0 && !req.TerminateSessions {
			return "", UnsafePurgeRefusal{Live: live}
		}
	}
	// an already-revoked node MAY purge — revocation is purge's point of
	// no return, and if it has already passed the ordering is inherently
	// satisfied: no deletion can precede a revocation that already exists.
	// This is exactly the lawful retry path for a purge that failed after
	// its revoke stage — refusing it would strand residue forever.
	key := endpointKey(prof.Host, int(prof.Port), prof.User)
	opID := newOpID()
	if !o.claimEndpoint(key, opID) {
		return "", ErrEndpointBusy
	}
	claimed := false
	defer func() {
		if !claimed {
			o.releaseEndpoint(key)
		}
	}()
	if err := o.checkDurableBusy(ctx, key); err != nil {
		return "", err
	}

	payload, _ := json.Marshal(map[string]any{
		"mode": req.Mode, "terminate_sessions": req.TerminateSessions,
		"node_id": req.NodeID,
	})
	if _, err := o.q.CreateNodeOp(ctx, gen.CreateNodeOpParams{
		ID: opID, Kind: "uninstall", State: "queued",
		Stage:        "",
		NodeID:       sqlNullString(req.NodeID),
		EndpointHost: prof.Host, EndpointPort: sqlNullInt64(int64(prof.Port)),
		EndpointUser: prof.User, HostKeyFp: hostKeyFP,
		Payload: string(payload),
	}); err != nil {
		return "", fmt.Errorf("operation commit: %w", err)
	}

	st := &opState{
		opID: opID, kind: "uninstall", nodeID: req.NodeID,
		host: prof.Host, port: int(prof.Port), user: prof.User,
		hostKeyFP: hostKeyFP, profileID: req.SSHProfileID,
	}
	o.emitOp(st, "uninstall", "queued", "", "")
	claimed = true // the executor's completion now owns the release
	go func() {
		defer func() {
			o.mu.Lock()
			delete(o.running, key)
			o.mu.Unlock()
		}()
		o.executeUninstall(context.Background(), st, req)
	}()
	return opID, nil
}

// executeUninstall runs the mode-appropriate stage subset.
func (o *Orchestrator) executeUninstall(ctx context.Context, st *opState, req UninstallRequest) {
	ctx, cancel := context.WithTimeout(ctx, o.opTimeout())
	defer cancel()
	fail := func(stage string, class string, err error) {
		o.setStage(ctx, st, stage)
		_, _ = o.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
			State: "failed", FailureClass: class, ID: st.opID,
		})
		o.emitOp(st, "uninstall", "failed", stage, class)
	}
	claimed, err := o.q.ClaimNodeOp(ctx, st.opID)
	if err != nil || claimed == 0 {
		return
	}
	o.emitOp(st, "uninstall", "running", "identity", "")

	if err := o.verifyEndpointUnchanged(ctx, st); err != nil {
		fail("identity", "endpoint_conflict", err)
		return
	}
	c, err := o.connectProfile(ctx, st)
	if err != nil {
		fail("identity", "transport", err)
		return
	}

	// identity — the wrong machine is a conflict in every mode; only a
	// missing/broken binding is tolerable, and only in purge, because
	// residue cleanup on a partially-removed machine is exactly purge's job
	o.setStage(ctx, st, "identity")
	if err := o.verifyRemoteNodeIdentity(ctx, st, c); err != nil {
		var mismatch IdentityMismatch
		if errors.As(err, &mismatch) {
			fail("identity", "identity_mismatch", err)
			return
		}
		if req.Mode == "disable" {
			fail("identity", "identity_probe", err)
			return
		}
	}

	if req.Mode == "disable" {
		o.setStage(ctx, st, "disable")
		if err := o.stageDisable(ctx, st, c); err != nil {
			fail("disable", "disable", err)
			return
		}
		// the surviving-PTY fact is explicit in the durable evidence —
		// disable never claims process death
		o.mergePayload(ctx, st.opID, map[string]any{
			"disable_marker": "service_disabled",
			"detail":         "control service stopped and disabled; already-running PTY hosts may survive unmanaged — that fact is explicit, never hidden",
		})
		o.setStage(ctx, st, "commit")
		_, _ = o.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
			State: "succeeded", FailureClass: "", ID: st.opID,
		})
		o.emitOp(st, "uninstall", "succeeded", "commit", "")
		return
	}

	// purge path — terminate/drain/disable/revoke/purge/commit
	if err := o.stageTerminateSessions(ctx, st); err != nil {
		fail("terminate", "terminate", err)
		return
	}
	if err := o.stageDrain(ctx, st); err != nil {
		fail("drain", "drain", err)
		return
	}
	o.setStage(ctx, st, "disable")
	if err := o.stageDisable(ctx, st, c); err != nil {
		fail("disable", "disable", err)
		return
	}
	// revoke BEFORE any credential deletion — the deliberate point of no
	// return, audited distinctly. Failure here aborts before deletion.
	o.setStage(ctx, st, "revoke")
	if err := o.stageRevoke(ctx, st, req); err != nil {
		fail("revoke", "revoke", err)
		return
	}
	o.setStage(ctx, st, "purge")
	if err := o.stagePurge(ctx, st, c); err != nil {
		// deletion failure after revocation may retry purge — the node
		// is already revoked, so retry is lawful and honest
		fail("purge", "purge", err)
		return
	}
	o.setStage(ctx, st, "commit")
	_, _ = o.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
		State: "succeeded", FailureClass: "", ID: st.opID,
	})
	o.emitOp(st, "uninstall", "succeeded", "commit", "")
}

// stageDisable stops and disables exactly the owned control unit —
// disable leaves the unit file in place (purged only in the purge
// stage); a disabled unit never starts at login, and stop is best-effort
// because an already-stopped unit is not a failure.
func (o *Orchestrator) stageDisable(ctx context.Context, st *opState, c connHandle) error {
	_, _ = capture(ctx, c, remoteBinary, "service", "stop")
	if _, err := capture(ctx, c, "systemctl", "--user", "disable", "terminu-node.service"); err != nil {
		return fmt.Errorf("service disable: %w", err)
	}
	return nil
}

// stageRevoke retires central trust with its own distinct audit — the
// point of no return before credential deletion. The principal is the
// operator whose confirmed intent this operation executes. When the node
// is already revoked (a retried purge whose first attempt failed after
// revoking), the stage is vacuous: no new mutation occurs, so no new
// audit is owed — the durable payload carries the evidence instead.
func (o *Orchestrator) stageRevoke(ctx context.Context, st *opState, req UninstallRequest) error {
	node, err := o.q.GetNode(ctx, st.nodeID)
	if err != nil {
		return fmt.Errorf("node state: %w", err)
	}
	if node.RevokedAt.Valid {
		o.mergePayload(ctx, st.opID, map[string]any{
			"revoke_mode": "already_revoked",
			"detail":      "central trust was already retired — the point of no return passed in an earlier attempt; ordering is inherently satisfied",
		})
		return nil
	}
	op := broker.Op{
		Actor:  req.Actor,
		Action: "node.revoke", Target: st.nodeID,
		Risk: broker.RiskConfirmed,
		Argv: []string{"revoke", "purge-ordered"},
	}
	return o.br.Execute(ctx, op, func() error {
		if _, err := o.q.RevokeNode(ctx, gen.RevokeNodeParams{
			RevokeReason: "uninstall purge",
			ID:           st.nodeID,
		}); err != nil {
			return err
		}
		if err := o.q.AbortNodeRotation(ctx, st.nodeID); err != nil {
			return err
		}
		o.nodes.RevokeChannel(st.nodeID)
		return nil
	})
}
