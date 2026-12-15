package binding

import (
	"testing"
)

func cand(id string) EnrollmentCandidate {
	return EnrollmentCandidate{
		EnrollmentID: id, NodeID: "n_abc", CentralURL: "https://central.example",
		TLSMode: "webpki",
	}
}

// Ref: §15 — an incomplete enrollment candidate for the same enrollment
// ID/node/central/trust is a resumable attempt; one differing in any
// identity material is a local conflict, never silent replacement.
func TestStageEnrollmentResumeSameCandidate(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, priv1, err := store.StageEnrollmentKey(cand("e_1"))
	if err != nil {
		t.Fatal(err)
	}
	k, priv2, err := store.StageEnrollmentKey(cand("e_1"))
	if err != nil {
		t.Fatalf("identical retry must resume, got %v", err)
	}
	if !priv1.Equal(priv2) {
		t.Fatal("resume must reuse the same staged key — the idempotent same-key retry depends on it")
	}
	if k.StagedEnrollmentID != "e_1" {
		t.Fatalf("candidate identity not persisted: %q", k.StagedEnrollmentID)
	}
}

func TestStageEnrollmentConflictingCandidate(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.StageEnrollmentKey(cand("e_1")); err != nil {
		t.Fatal(err)
	}
	for _, differing := range []EnrollmentCandidate{
		cand("e_2"), // different enrollment id
		{EnrollmentID: "e_1", NodeID: "n_other", CentralURL: "https://central.example", TLSMode: "webpki"},
		{EnrollmentID: "e_1", NodeID: "n_abc", CentralURL: "https://other.example", TLSMode: "webpki"},
		{EnrollmentID: "e_1", NodeID: "n_abc", CentralURL: "https://central.example", TLSMode: "pin", TLSSPKI: "ab"},
	} {
		if _, _, err := store.StageEnrollmentKey(differing); err != ErrEnrollmentConflict {
			t.Fatalf("differing candidate %+v: err = %v, want conflict", differing, err)
		}
	}
	// the original candidate still resumes — conflict never replaced it
	if _, _, err := store.StageEnrollmentKey(cand("e_1")); err != nil {
		t.Fatalf("original candidate must still resume after conflicts: %v", err)
	}
}

func TestPromoteClearsCandidateIdentity(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.StageEnrollmentKey(cand("e_1")); err != nil {
		t.Fatal(err)
	}
	if err := store.PromoteStagedKey(); err != nil {
		t.Fatal(err)
	}
	k, err := store.LoadKeys()
	if err != nil {
		t.Fatal(err)
	}
	if k.StagedEnrollmentID != "" || k.StagedNodeID != "" || k.StagedCentralURL != "" || k.StagedTLSMode != "" {
		t.Fatalf("candidate identity survives promotion: %+v", k)
	}
	// a fresh enrollment after promotion stages cleanly — no residue conflict
	if _, _, err := store.StageEnrollmentKey(cand("e_2")); err != nil {
		t.Fatalf("post-promotion staging: %v", err)
	}
}
