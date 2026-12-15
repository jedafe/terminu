package nodeboot

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: §15 — purge without explicit terminate_sessions refuses while any
// process-owning generation remains; there is no purge-but-leave path.
func TestUninstallValidationPurgeUnsafeRefuses(t *testing.T) {
	rig := newBootRig(t, false)
	seedNodeRow(t, rig, "n_un", 1, 1)
	seedLiveSession(t, rig, "n_un", "s_live")
	pid := rig.seedProfile(t)
	_, err := rig.o.Uninstall(context.Background(), UninstallRequest{
		NodeID: "n_un", SSHProfileID: pid, Mode: "purge",
	})
	if err == nil {
		t.Fatal("purge with live generations and no termination choice must refuse")
	}
	var unsafe UnsafePurgeRefusal
	if !errors.As(err, &unsafe) {
		t.Fatalf("refusal must be the typed unsafe-purge: %v", err)
	}
	if unsafe.Live != 1 {
		t.Fatalf("live evidence: %d", unsafe.Live)
	}
	// explicit termination choice passes validation — execution may fail
	// later, never with this refusal
	if _, err := rig.o.Uninstall(context.Background(), UninstallRequest{
		NodeID: "n_un", SSHProfileID: pid, Mode: "purge", TerminateSessions: true,
	}); err != nil {
		if errors.As(err, &unsafe) {
			t.Fatalf("explicit termination choice must not hit the refusal: %v", err)
		}
	}
}

// disable mode never carries the purge refusal — surviving PTYs are an
// explicit fact of disable, not a blocker.
func TestUninstallValidationDisableNeverUnsafe(t *testing.T) {
	rig := newBootRig(t, false)
	seedNodeRow(t, rig, "n_un", 1, 1)
	seedLiveSession(t, rig, "n_un", "s_live")
	pid := rig.seedProfile(t)
	if _, err := rig.o.Uninstall(context.Background(), UninstallRequest{
		NodeID: "n_un", SSHProfileID: pid, Mode: "disable",
	}); err != nil {
		var unsafe UnsafePurgeRefusal
		if errors.As(err, &unsafe) {
			t.Fatalf("disable must never hit the purge refusal: %v", err)
		}
	}
}

func TestUninstallValidationBadModeRefuses(t *testing.T) {
	rig := newBootRig(t, false)
	seedNodeRow(t, rig, "n_un", 1, 1)
	pid := rig.seedProfile(t)
	for _, mode := range []string{"", "delete", "PURGE", "remove"} {
		if _, err := rig.o.Uninstall(context.Background(), UninstallRequest{
			NodeID: "n_un", SSHProfileID: pid, Mode: mode,
		}); err == nil {
			t.Fatalf("mode %q must refuse — vocabulary is exact", mode)
		}
	}
}

// Purge of an already-revoked node is LAWFUL — the point of no return
// has already passed, so deletion cannot violate ordering. This is the
// retry path for a purge that failed after its revoke stage: refusing
// it would strand residue with no assisted recovery, forever.
func TestUninstallPurgeAlreadyRevokedLawful(t *testing.T) {
	rig := newBootRig(t, false)
	seedNodeRow(t, rig, "n_un", 1, 1)
	if _, err := rig.q.RevokeNode(context.Background(), gen.RevokeNodeParams{RevokeReason: "test", ID: "n_un"}); err != nil {
		t.Fatal(err)
	}
	pid := rig.seedProfile(t)
	opID, err := rig.o.Uninstall(context.Background(), UninstallRequest{
		NodeID: "n_un", SSHProfileID: pid, Mode: "purge", TerminateSessions: true,
	})
	if err != nil {
		t.Fatalf("already-revoked purge must pass validation — the retry path depends on it: %v", err)
	}
	if opID == "" {
		t.Fatal("committed operation id missing")
	}
}

// The vacuous revoke stage: an already-revoked node produces no new
// mutation and no new audit — the durable payload is the evidence.
func TestStageRevokeVacuousWhenAlreadyRevoked(t *testing.T) {
	rig := newBootRig(t, false)
	seedNodeRow(t, rig, "n_rv", 1, 1)
	if _, err := rig.q.RevokeNode(context.Background(), gen.RevokeNodeParams{RevokeReason: "earlier attempt", ID: "n_rv"}); err != nil {
		t.Fatal(err)
	}
	opID := newOpID()
	if _, err := rig.q.CreateNodeOp(context.Background(), gen.CreateNodeOpParams{
		ID: opID, Kind: "uninstall", State: "running", Stage: "revoke",
		NodeID:  sql.NullString{String: "n_rv", Valid: true},
		Payload: "{}", EndpointHost: "h", EndpointUser: "u",
	}); err != nil {
		t.Fatal(err)
	}
	st := &opState{opID: opID, nodeID: "n_rv"}
	if err := rig.o.stageRevoke(context.Background(), st, UninstallRequest{NodeID: "n_rv"}); err != nil {
		t.Fatalf("vacuous revoke must succeed: %v", err)
	}
	op, err := rig.q.GetNodeOp(context.Background(), opID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(op.Payload, "already_revoked") {
		t.Fatalf("vacuous evidence must be durable in the payload, got %q", op.Payload)
	}
}

// stagePurge removes exactly the owned paths and nothing else — foreign
// files in the scratch root are evidence ownership validation is exact.
func TestStagePurgeExactOwnership(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "node_id=n_x")
	fakebin(t, "yes")
	// foreign evidence — must survive purge untouched
	foreign := filepath.Join(rig.scratch, ".local/bin/other-tool")
	if err := os.WriteFile(foreign, []byte("foreign"), 0700); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(rig.scratch, ".local/state/terminu-node")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "keys.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	o := testOrchestrator(t)
	st := &opState{nodeID: "n_x"}
	if err := o.stagePurge(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rig.scratch, ".local/bin/terminu-node")); !os.IsNotExist(err) {
		t.Fatal("owned binary must be removed")
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatal("owned state directory must be removed")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal("foreign files must survive — ownership validation is exact, never broad removal")
	}
}
