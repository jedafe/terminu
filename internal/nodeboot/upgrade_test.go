package nodeboot

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/db/gen"
)

// seedNodeRow writes the durable node truth upgrade validation reads.
func seedNodeRow(t *testing.T, rig *bootRig, nodeID string, hostMin, hostMax int64) {
	t.Helper()
	err := rig.q.CreateNode(context.Background(), gen.CreateNodeParams{
		ID: nodeID, PublicKey: "cHVi", KeyFingerprint: "fp",
		KeyVersion: 1, HighestKeyVersion: 1,
		Hostname: "h", OsUser: "u", BootID: "b",
		BuildVersion: "v1.0.0", Goos: "linux", Goarch: "amd64",
		ControlProtoMin: 1, ControlProtoMax: 1,
		HostProtoMin: hostMin, HostProtoMax: hostMax,
		TlsMode: "webpki", CentralUrl: "https://central.test", EnrolledAt: "now",
	})
	if err != nil {
		t.Fatalf("seed node: %v", err)
	}
}

// Ref: §15 — the identity stage is the wrong-machine guard: upgrading an
// endpoint whose binding proves a DIFFERENT node refuses before any
// mutation, never silently migrating the upgrade.
func TestUpgradeIdentityMismatchRefuses(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "node_id=n_other\nkey_fingerprint=ab\nversion=1")
	o := testOrchestrator(t)
	st := &opState{nodeID: "n_target"}
	err := o.verifyRemoteNodeIdentity(context.Background(), st, rig.conn)
	if err == nil {
		t.Fatal("mismatched remote binding must refuse — wrong-machine upgrade is a conflict")
	}
	if !strings.Contains(err.Error(), "n_other") {
		t.Fatalf("refusal must carry the evidence: %v", err)
	}
}

func TestUpgradeIdentityMatchPasses(t *testing.T) {
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "node_id=n_target\nkey_fingerprint=ab\nversion=1")
	o := testOrchestrator(t)
	st := &opState{nodeID: "n_target"}
	if err := o.verifyRemoteNodeIdentity(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("matching identity: %v", err)
	}
}

// Identity failure on a machine without the managed binary is honest
// evidence — never a silent proceed.
func TestUpgradeIdentityMissingBinaryRefuses(t *testing.T) {
	rig := newSSHRig(t)
	o := testOrchestrator(t)
	st := &opState{nodeID: "n_target"}
	if err := o.verifyRemoteNodeIdentity(context.Background(), st, rig.conn); err == nil {
		t.Fatal("missing binary must refuse — there is nothing to upgrade")
	}
}

// Ref: §15 — breaking host-protocol change with live generations refuses
// at validation unless the operator explicitly accepted unmanaged
// survival; absence of the flag is a refusal, never a clickable warning.
func TestUpgradeValidationIncompatibleRefusal(t *testing.T) {
	rig := newBootRig(t, true)
	// the seeded artifact speaks host protocol exactly 1 — a node whose
	// generations run a non-overlapping range makes the upgrade breaking
	seedNodeRow(t, rig, "n_up", 2, 2)
	seedLiveSession(t, rig, "n_up", "s_live")
	pid := rig.seedProfile(t)
	_, err := rig.o.Upgrade(context.Background(), UpgradeRequest{
		NodeID: "n_up", SSHProfileID: pid, ArtifactVersion: "v9.9.9",
	})
	if err == nil {
		t.Fatal("breaking upgrade with live generations must refuse at validation")
	}
	var incomp IncompatibleRefusal
	if !errors.As(err, &incomp) {
		t.Fatalf("refusal must be the typed incompatibility: %v", err)
	}
	if incomp.Live != 1 {
		t.Fatalf("live count evidence: %d", incomp.Live)
	}
	// the override proceeding past validation is the explicit-choice proof —
	// execution may fail later for transport reasons, never the refusal
	if _, err := rig.o.Upgrade(context.Background(), UpgradeRequest{
		NodeID: "n_up", SSHProfileID: pid, ArtifactVersion: "v9.9.9",
		AllowUnmanagedIncompatible: true,
	}); err != nil {
		if errors.As(err, &incomp) {
			t.Fatalf("explicit override must not hit the refusal: %v", err)
		}
	}
}

// With zero live sessions the same breaking upgrade is lawful — nothing
// survives unmanaged when nothing is alive.
func TestUpgradeValidationIncompatibleNoLiveSessions(t *testing.T) {
	rig := newBootRig(t, true)
	seedNodeRow(t, rig, "n_up", 2, 2)
	pid := rig.seedProfile(t)
	if _, err := rig.o.Upgrade(context.Background(), UpgradeRequest{
		NodeID: "n_up", SSHProfileID: pid, ArtifactVersion: "v9.9.9",
	}); err != nil {
		var incomp IncompatibleRefusal
		if errors.As(err, &incomp) {
			t.Fatalf("zero-live-session upgrade must not refuse as breaking: %v", err)
		}
	}
}

// seedLiveSession inserts one non-terminal node-target session row.
func seedLiveSession(t *testing.T, rig *bootRig, nodeID, sessID string) {
	t.Helper()
	err := rig.q.CreateSession(context.Background(), gen.CreateSessionParams{
		ID: sessID, Name: "live", TargetKind: "node", TargetID: nodeID,
		Cwd: "/", Shell: "/bin/sh", State: "working", Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatalf("seed session: %v", err)
	}
}

func TestBuildMatchesSpelling(t *testing.T) {
	for _, tc := range [][3]string{
		{"v1.2.3", "v1.2.3", "yes"}, {"1.2.3", "v1.2.3", "yes"},
		{"v1.2.3", "1.2.3", "yes"}, {"v1.2.4", "v1.2.3", "no"},
	} {
		got := buildMatches(tc[0], tc[1])
		want := tc[2] == "yes"
		if got != want {
			t.Fatalf("buildMatches(%q,%q) = %v, want %v", tc[0], tc[1], got, want)
		}
	}
}

// The incompatibility refusal is explicit about consequence and override
// path — never an ambiguous warning.
func TestIncompatibleRefusalMessage(t *testing.T) {
	err := IncompatibleRefusal{Live: 3}
	if !strings.Contains(err.Error(), "unmanaged") || !strings.Contains(err.Error(), "allow_unmanaged_incompatible") {
		t.Fatalf("refusal must render consequence and exact override: %v", err)
	}
}
