package nodeboot

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/15-remote-node-daemon.md — SSH-assisted upgrade.
// The endpoint-exact stage sequence identity/preflight → copy → verify →
// install → controlled restart → authenticated-channel wait → generation
// reconciliation → cleanup/commit. It does not re-enroll, rotate keys, or
// rewrite the binding; if the restarted control cannot prove the same node
// identity on central, the operation cannot be reported healthy.

// UpgradeRequest is the validated operator intent.
type UpgradeRequest struct {
	NodeID                     string
	SSHProfileID               int64  `json:"ssh_profile_id"`
	ArtifactVersion            string `json:"artifact_version,omitempty"`
	AllowUnmanagedIncompatible bool   `json:"allow_unmanaged_incompatible"`
}

// Upgrade validates intent, snapshots endpoint identity durably, commits
// the operation row, and launches asynchronous execution — the response
// is the op id, never a claim the upgrade applied.
func (o *Orchestrator) Upgrade(ctx context.Context, req UpgradeRequest) (string, error) {
	node, err := o.q.GetNode(ctx, req.NodeID)
	if err != nil {
		return "", fmt.Errorf("node: %w", err)
	}
	if node.RevokedAt.Valid {
		return "", fmt.Errorf("node revoked — upgrade requires live trust")
	}
	prof, err := o.q.GetSSHProfile(ctx, req.SSHProfileID)
	if err != nil {
		return "", fmt.Errorf("ssh profile: %w", err)
	}
	hostKeyFP, err := o.trustedFingerprint(ctx, prof.Host, int(prof.Port))
	if err != nil {
		return "", err
	}
	version := req.ArtifactVersion
	if version == "" {
		version = o.defaultArtifactVersion()
	}
	if version == "" {
		return "", fmt.Errorf("no artifact version available — distribution is unavailable and none was requested")
	}
	if !o.versionAvailable(version) {
		return "", fmt.Errorf("artifact version %s unavailable — no trusted digest exists", version)
	}
	// serialization — the endpoint identity is the unit, exactly as
	// bootstrap; concurrent assisted mutation never interleaves
	key := endpointKey(prof.Host, int(prof.Port), prof.User)
	o.mu.Lock()
	if _, busy := o.running[key]; busy {
		o.mu.Unlock()
		return "", ErrEndpointBusy
	}
	o.mu.Unlock()
	active, err := o.q.ListOpenNodeOps(ctx)
	if err != nil {
		return "", err
	}
	for _, op := range active {
		if op.Kind == "bootstrap" || op.Kind == "upgrade" || op.Kind == "uninstall" {
			if endpointKey(op.EndpointHost, int(op.EndpointPort.Int64), op.EndpointUser) == key {
				return "", ErrEndpointBusy
			}
		}
	}

	// validation-time compatibility gate: the artifact's host protocol
	// range against the node's reported range — a breaking change with
	// live generations refuses synchronously rather than mid-operation,
	// unless the operator explicitly accepted unmanaged survival
	if art, ok := o.artifactFacts(version, node.Goos, node.Goarch); ok {
		overlap := min(int64(art.HostProtocol.Max), node.HostProtoMax) >= max(int64(art.HostProtocol.Min), node.HostProtoMin)
		if !overlap {
			live, err := o.q.CountLiveNodeSessionsForNode(ctx, req.NodeID)
			if err != nil {
				return "", err
			}
			if live > 0 && !req.AllowUnmanagedIncompatible {
				return "", IncompatibleRefusal{Live: live}
			}
		}
	}

	opID := newOpID()
	payload, _ := json.Marshal(map[string]any{
		"artifact_version":             version,
		"allow_unmanaged_incompatible": req.AllowUnmanagedIncompatible,
		"node_id":                      req.NodeID,
	})
	if _, err := o.q.CreateNodeOp(ctx, gen.CreateNodeOpParams{
		ID: opID, Kind: "upgrade", State: "queued",
		Stage:        "",
		NodeID:       sqlNullString(req.NodeID),
		EndpointHost: prof.Host, EndpointPort: sqlNullInt64(int64(prof.Port)),
		EndpointUser: prof.User, HostKeyFp: hostKeyFP,
		Payload: string(payload),
	}); err != nil {
		return "", fmt.Errorf("operation commit: %w", err)
	}

	st := &opState{
		opID: opID, kind: "upgrade", nodeID: req.NodeID,
		host: prof.Host, port: int(prof.Port), user: prof.User,
		hostKeyFP: hostKeyFP, profileID: req.SSHProfileID,
	}
	o.emitOp(st, "upgrade", "queued", "", "")
	o.mu.Lock()
	o.running[key] = opID
	o.mu.Unlock()
	go func() {
		defer func() {
			o.mu.Lock()
			delete(o.running, key)
			o.mu.Unlock()
		}()
		o.executeUpgrade(context.Background(), st, version, req.AllowUnmanagedIncompatible)
	}()
	return opID, nil
}

// executeUpgrade runs the endpoint-exact stage sequence. Every failure
// closes the op with a failure class — never reconstructed as success.
func (o *Orchestrator) executeUpgrade(ctx context.Context, st *opState, version string, allowIncompatible bool) {
	ctx, cancel := context.WithTimeout(ctx, o.opTimeout())
	defer cancel()
	fail := func(stage string, class string, err error) {
		o.setStage(ctx, st, stage)
		_, _ = o.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
			State: "failed", FailureClass: class, ID: st.opID,
		})
		o.emitOp(st, "upgrade", "failed", stage, class)
	}
	// claim: the running transition must commit before any remote side
	// effect — a queued row's claim is what makes restart recovery safe
	claimed, err := o.q.ClaimNodeOp(ctx, st.opID)
	if err != nil || claimed == 0 {
		return // raced or crashed — the row's durable state is the truth
	}
	o.emitOp(st, "upgrade", "running", "identity", "")

	if err := o.verifyEndpointUnchanged(ctx, st); err != nil {
		fail("identity", "endpoint_conflict", err)
		return
	}
	c, err := o.connectProfile(ctx, st)
	if err != nil {
		fail("identity", "transport", err)
		return
	}

	// identity: the remote binding must prove this exact node — upgrading
	// a machine enrolled as a different node is a conflict, never a
	// mutation of the wrong endpoint
	o.setStage(ctx, st, "identity")
	if err := o.verifyRemoteNodeIdentity(ctx, st, c); err != nil {
		fail("identity", "identity_mismatch", err)
		return
	}
	// preflight: arch/artifact resolution plus the compatibility gate —
	// a breaking host-protocol change with live generations refuses
	// unless the operator explicitly accepted unmanaged survival
	if err := o.stageUpgradePreflight(ctx, st, c, version, allowIncompatible); err != nil {
		fail("preflight", "preflight", err)
		return
	}
	defer st.acquired.File.Close()
	// copy/verify/install — exactly bootstrap's artifact discipline
	if err := o.stageCopyVerifyInstall(ctx, st, c); err != nil {
		fail("install", "install", err)
		return
	}
	// controlled restart — systemd-managed installs only; a foreground
	// or operator-supervised install cannot be restarted through SSH and
	// the operation says so honestly rather than guessing at processes
	o.setStage(ctx, st, "restart")
	if err := o.stageUpgradeRestart(ctx, st, c); err != nil {
		fail("restart", "restart", err)
		return
	}
	// authenticated-channel wait — the restarted control must prove the
	// same node identity; without that proof there is no healthy upgrade
	o.setStage(ctx, st, "channel")
	if err := o.awaitUpgradedChannel(ctx, st, version); err != nil {
		fail("channel", "channel_unproven", err)
		return
	}
	// generation reconciliation — the new control's authenticated
	// inventory is itself the spawn-capability proof; retire marking of
	// superseded generations is the new control's own lifecycle, already
	// durable centrally. Nothing further is claimable here.
	o.setStage(ctx, st, "generations")
	// commit — real stage truth closes the operation
	o.setStage(ctx, st, "commit")
	_, _ = o.q.CloseNodeOp(ctx, gen.CloseNodeOpParams{
		State: "succeeded", FailureClass: "", ID: st.opID,
	})
	o.emitOp(st, "upgrade", "succeeded", "commit", "")
}

// IdentityMismatch is the wrong-machine conflict — the remote binding
// proves a different node, and no lifecycle operation may proceed.
type IdentityMismatch struct{ Remote, Want string }

func (e IdentityMismatch) Error() string {
	return fmt.Sprintf("remote binding is node %s, not %s — refusing to mutate the wrong machine", e.Remote, e.Want)
}

// verifyRemoteNodeIdentity runs the identity probe and refuses unless the
// remote binding is exactly this node — the wrong-machine upgrade is a
// conflict before any mutation. A missing or broken binary is distinct
// evidence: purge tolerates it (residue cleanup is exactly its job) while
// every other operation refuses.
func (o *Orchestrator) verifyRemoteNodeIdentity(ctx context.Context, st *opState, c connHandle) error {
	out, err := capture(ctx, c, remoteBinary, "identity")
	if err != nil {
		return fmt.Errorf("identity probe — the managed binary is absent or broken at %s: %w", remoteBinary, err)
	}
	id := parseIdentity(out)
	if id["node_id"] != st.nodeID {
		return IdentityMismatch{Remote: id["node_id"], Want: st.nodeID}
	}
	return nil
}
