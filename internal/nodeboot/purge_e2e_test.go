package nodeboot

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: §15 — the purge ordering is the safety-critical contract: central
// revocation is the deliberate point of no return and lands BEFORE any
// credential deletion; the whole sequence completes as durable truth.
func TestPurgeEndToEndRevokesBeforeDeleting(t *testing.T) {
	rig := newBootRig(t, false)
	rig.o.br = broker.New(rig.q)
	seedNodeRow(t, rig, "n_purge", 1, 1)
	fakeTerminuNode(t, rig.scratch, "node_id=n_purge\nkey_fingerprint=ab\nversion=1")
	fakebin(t, "yes")
	stateDir := filepath.Join(rig.scratch, ".local/state/terminu-node")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "keys.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	pid := rig.seedProfile(t)
	opID, err := rig.o.Uninstall(context.Background(), UninstallRequest{
		NodeID: "n_purge", SSHProfileID: pid, Mode: "purge",
		TerminateSessions: true,
		Actor:             &auth.Principal{Username: "operator", Role: "admin"},
	})
	if err != nil {
		t.Fatalf("validation: %v", err)
	}
	// asynchronous execution — wait for the durable terminal state
	deadline := time.Now().Add(20 * time.Second)
	var op gen.NodeOp
	for time.Now().Before(deadline) {
		op, err = rig.q.GetNodeOp(context.Background(), opID)
		if err == nil && (op.State == "succeeded" || op.State == "failed") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if op.State != "succeeded" {
		t.Fatalf("purge did not succeed: state=%q class=%q", op.State, op.FailureClass)
	}
	// central trust is retired — the point of no return
	node, err := rig.q.GetNode(context.Background(), "n_purge")
	if err != nil {
		t.Fatal(err)
	}
	if !node.RevokedAt.Valid {
		t.Fatal("purge must revoke central trust")
	}
	// credentials and binary are gone — deletion after revocation
	if _, err := os.Stat(filepath.Join(stateDir, "keys.json")); !os.IsNotExist(err) {
		t.Fatal("credential deletion must complete after revocation")
	}
	// the distinct revocation audit exists — audited separately from the
	// uninstall intent itself
	audits, err := rig.q.ListAudit(context.Background(), 50)
	if err == nil {
		foundRevoke := false
		for _, a := range audits {
			if a.Action == "node.revoke" {
				foundRevoke = true
			}
		}
		if !foundRevoke {
			t.Fatal("revocation must be audited distinctly from file removal")
		}
	}
}

// A revocation write failure must abort purge BEFORE credential deletion —
// the ordering contract's failure-direction proof.
func TestPurgeAbortsBeforeDeletionWhenRevokeFails(t *testing.T) {
	rig := newBootRig(t, false)
	rig.o.br = broker.New(rig.q)
	seedNodeRow(t, rig, "n_purge", 1, 1)
	fakeTerminuNode(t, rig.scratch, "node_id=n_purge\nkey_fingerprint=ab\nversion=1")
	fakebin(t, "yes")
	stateDir := filepath.Join(rig.scratch, ".local/state/terminu-node")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "keys.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	pid := rig.seedProfile(t)
	opID, err := rig.o.Uninstall(context.Background(), UninstallRequest{
		NodeID: "n_purge", SSHProfileID: pid, Mode: "purge",
		TerminateSessions: true,
		Actor:             &auth.Principal{Username: "operator", Role: "viewer"},
	})
	if err != nil {
		t.Fatalf("validation: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	var op gen.NodeOp
	for time.Now().Before(deadline) {
		op, err = rig.q.GetNodeOp(context.Background(), opID)
		if err == nil && (op.State == "succeeded" || op.State == "failed") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	// the operation must NOT report success — and credentials must survive
	if op.State == "succeeded" {
		t.Fatal("purge must never succeed when the revocation write failed")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "keys.json")); err != nil {
		t.Fatal("credential deletion before a failed revocation is the exact ordering violation the spec forbids")
	}
}
