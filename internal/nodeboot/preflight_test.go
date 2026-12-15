package nodeboot

import (
	"context"
	"strings"
	"testing"
)

func TestStagePreflightLingeringMissingRefusesByDefault(t *testing.T) {
	rig := newSSHRig(t)
	fakebin(t, "no") // systemd present, lingering disabled
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	err := o.stagePreflight(context.Background(), st, rig.conn, false)
	if err == nil {
		t.Fatal("missing lingering must fail by default — bootstrap never silently degrades persistence")
	}
	if !strings.Contains(err.Error(), "allow_session_bound") {
		t.Fatalf("failure must carry the override path honestly: %v", err)
	}
}

func TestStagePreflightLingeringMissingProceedsWithOverride(t *testing.T) {
	rig := newSSHRig(t)
	fakebin(t, "no")
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	if err := o.stagePreflight(context.Background(), st, rig.conn, true); err != nil {
		t.Fatalf("explicit session-bound override must proceed with degraded persistence: %v", err)
	}
}

func TestStagePreflightLingeringPresentClean(t *testing.T) {
	rig := newSSHRig(t)
	fakebin(t, "yes")
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	if err := o.stagePreflight(context.Background(), st, rig.conn, false); err != nil {
		t.Fatalf("persistent-capable endpoint must pass clean: %v", err)
	}
	// the writable directories genuinely exist in the scratch root —
	// preflight created them with real mkdir, not claims
	for _, dir := range []string{".local/bin", ".local/state/terminu-node"} {
		if _, err := statDir(rig.scratch, dir); err != nil {
			t.Fatalf("preflight must create %s: %v", dir, err)
		}
	}
}
