package nodeboot

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/db/gen"
)

// stageUpgradePreflight resolves the remote arch, acquires the trusted
// artifact, verifies the install is systemd-managed (assisted restart
// requires the supervisor), and applies the compatibility gate: a
// breaking host-protocol change while live generations own sessions
// refuses unless the operator explicitly accepted unmanaged survival.
func (o *Orchestrator) stageUpgradePreflight(ctx context.Context, st *opState, c connHandle, version string, allowIncompatible bool) error {
	o.setStage(ctx, st, "preflight")
	if err := o.probePlatform(ctx, st, c); err != nil {
		return err
	}
	if err := o.acquireFor(ctx, st, c, version); err != nil {
		return err
	}
	// the install must be systemd-managed — assisted upgrade owns the
	// controlled restart, and only the supervisor can perform it. A
	// foreground/manual install's honest answer is the manual path.
	if _, err := capture(ctx, c, remoteBinary, "service", "status"); err != nil {
		return fmt.Errorf("install is not systemd-managed — assisted upgrade cannot perform the controlled restart; manual upgrade remains available")
	}
	// compatibility gate: the new artifact's host protocol range must
	// overlap the running generations' range or their sessions go
	// unmanaged. The node's reported range is the generations' — hosts
	// are spawned by the control whose facts central durably carries.
	node, err := o.q.GetNode(ctx, st.nodeID)
	if err != nil {
		return err
	}
	newRange := st.acquired.Artifact.HostProtocol
	overlap := min(int64(newRange.Max), node.HostProtoMax) >= max(int64(newRange.Min), node.HostProtoMin)
	if !overlap {
		live, err := o.q.CountLiveNodeSessionsForNode(ctx, st.nodeID)
		if err != nil {
			return err
		}
		if live > 0 && !allowIncompatible {
			return IncompatibleRefusal{Live: live}
		}
	}
	return nil
}

// IncompatibleRefusal is the catalogued breaking-protocol refusal —
// never a clickable warning, always an explicit operator decision.
type IncompatibleRefusal struct{ Live int64 }

func (e IncompatibleRefusal) Error() string {
	return fmt.Sprintf("breaking host-protocol change with %d live session-owning generations — old PTYs would survive unmanaged and rollback would be required to manage them again; pass allow_unmanaged_incompatible only with that consequence accepted", e.Live)
}

// stageUpgradeRestart performs the controlled supervisor restart —
// exactly the owned unit, never process guessing.
func (o *Orchestrator) stageUpgradeRestart(ctx context.Context, st *opState, c connHandle) error {
	if _, err := capture(ctx, c, "systemctl", "--user", "restart", "terminu-node.service"); err != nil {
		return fmt.Errorf("controlled restart: %w", err)
	}
	return nil
}

// awaitUpgradedChannel waits for the restarted control's authenticated
// channel carrying the upgraded build — the only healthy-upgrade proof.
// Identity is inherent: the channel authenticates this exact node id.
func (o *Orchestrator) awaitUpgradedChannel(ctx context.Context, st *opState, version string) error {
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		st8 := o.nodes.State(st.nodeID)
		if st8.Reconciled && buildMatches(st8.BuildVer, version) {
			payload, _ := json.Marshal(map[string]any{
				"upgrade_marker": "healthy", "artifact": st.acquired.Artifact.SHA256,
				"source": st.acquired.Source, "build": st8.BuildVer,
			})
			_ = o.q.UpdateNodeOpPayload(ctx, gen.UpdateNodeOpPayloadParams{
				Payload: string(payload), ID: st.opID,
			})
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("operation timeout waiting for the upgraded channel — never reporting healthy without the node's own proof")
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("upgraded authenticated channel never arrived — the new control cannot prove this node identity, so the operation cannot be reported healthy")
}

// buildMatches compares the channel-reported build against the artifact
// release, tolerating exactly the leading-v spelling difference — never
// a fuzzy match on divergent versions.
func buildMatches(build, release string) bool {
	return strings.TrimPrefix(build, "v") == strings.TrimPrefix(release, "v")
}
