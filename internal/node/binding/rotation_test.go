package binding

import (
	"bytes"
	"crypto/ed25519"
	"testing"
)

// enrolledStore returns a store with an active v1 binding — the starting
// truth every rotation test needs.
func enrolledStore(t *testing.T) *Store {
	t.Helper()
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
	return store
}

// Ref: §15 — rotate_key is idempotent for the exact nonce/version: a
// repeated request returns the already-staged public key rather than
// generating a second candidate. Central crash-retransmit depends on it.
func TestStageRotationIdempotentSameNonce(t *testing.T) {
	store := enrolledStore(t)
	pub1, err := store.StageRotationKey("nonce-a", 2)
	if err != nil {
		t.Fatal(err)
	}
	pub2, err := store.StageRotationKey("nonce-a", 2)
	if err != nil {
		t.Fatalf("idempotent restage: %v", err)
	}
	if !pub1.Equal(pub2) {
		t.Fatal("same nonce/version must replay the same staged key")
	}
}

// A different rotation discards stale staged material — central allocates
// versions monotonically, so the older staged attempt is provably abandoned.
func TestStageRotationNewerDiscardsStale(t *testing.T) {
	store := enrolledStore(t)
	pub1, err := store.StageRotationKey("nonce-a", 2)
	if err != nil {
		t.Fatal(err)
	}
	pub2, err := store.StageRotationKey("nonce-b", 3)
	if err != nil {
		t.Fatal(err)
	}
	if pub1.Equal(pub2) {
		t.Fatal("a new rotation must stage fresh material")
	}
	// the first rotation can no longer commit — its material is gone
	if err := store.ActivateRotationKey("nonce-a", 2); err == nil {
		t.Fatal("stale rotation must not activate after replacement")
	}
}

// Ref: §15 — commit matching the staged nonce/version atomically activates
// the candidate AND retains the old key retired in the same write; commit
// for any other rotation is a protocol error, never a partial mutation.
func TestActivateRotationExactMatchOnly(t *testing.T) {
	store := enrolledStore(t)
	staged, err := store.StageRotationKey("nonce-a", 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]interface{}{{"nonce-b", 2}, {"nonce-a", 3}} {
		if err := store.ActivateRotationKey(bad[0].(string), bad[1].(int)); err == nil {
			t.Fatalf("commit for %v must refuse — protocol error", bad)
		}
	}
	// refused commits must not have mutated anything
	k, _ := store.LoadKeys()
	if k.RotationNonce != "nonce-a" || k.ActiveVersion != 1 {
		t.Fatalf("refused commit mutated state: %+v", k)
	}
	if err := store.ActivateRotationKey("nonce-a", 2); err != nil {
		t.Fatalf("exact commit: %v", err)
	}
	k, err = store.LoadKeys()
	if err != nil {
		t.Fatal(err)
	}
	if k.ActiveVersion != 2 {
		t.Fatalf("activation did not promote the candidate: version %d", k.ActiveVersion)
	}
	if k.RetiredKey == "" || k.RetiredVersion != 1 {
		t.Fatalf("retired key not retained in the same write: %+v", k)
	}
	if k.RotationKey != "" || k.RotationNonce != "" {
		t.Fatal("rotation staging must clear on activation")
	}
	// the new active key is exactly the staged candidate, and nothing
	// remains staged
	active, stagedAfter, err := store.RotationKeys()
	if err != nil {
		t.Fatal(err)
	}
	if stagedAfter != nil {
		t.Fatal("no staged key may remain after activation")
	}
	if !bytes.Equal(active.Public().(ed25519.PublicKey), staged) {
		t.Fatal("activated key is not the staged candidate")
	}
}

// Commit without any staged rotation is a protocol error.
func TestActivateWithoutStagingRefuses(t *testing.T) {
	store := enrolledStore(t)
	if err := store.ActivateRotationKey("nonce-a", 2); err == nil {
		t.Fatal("commit without staging must refuse")
	}
}

// Ref: §15 — abort before commit discards staged material and leaves the
// old key active; it is exact-match and idempotent cleanup.
func TestAbortRotationSemantics(t *testing.T) {
	store := enrolledStore(t)
	if _, err := store.StageRotationKey("nonce-a", 2); err != nil {
		t.Fatal(err)
	}
	if err := store.AbortRotation("nonce-b", 2); err == nil {
		t.Fatal("abort for a different rotation must refuse")
	}
	k, _ := store.LoadKeys()
	if k.RotationNonce != "nonce-a" {
		t.Fatal("refused abort must not clear the staged rotation")
	}
	if err := store.AbortRotation("nonce-a", 2); err != nil {
		t.Fatalf("exact abort: %v", err)
	}
	k, _ = store.LoadKeys()
	if k.RotationKey != "" || k.ActiveVersion != 1 {
		t.Fatalf("abort must discard staging and keep the old key active: %+v", k)
	}
	// idempotent: nothing staged — no error
	if err := store.AbortRotation("nonce-a", 2); err != nil {
		t.Fatalf("abort with nothing staged is idempotent cleanup: %v", err)
	}
}

// Ref: §15 — only central's ready-frame confirmation of the new current
// version lets the retired key leave the durable file.
func TestConfirmPromotionGating(t *testing.T) {
	store := enrolledStore(t)
	if _, err := store.StageRotationKey("nonce-a", 2); err != nil {
		t.Fatal(err)
	}
	if err := store.ActivateRotationKey("nonce-a", 2); err != nil {
		t.Fatal(err)
	}
	// confirmation of the wrong version retains the retired key
	if err := store.ConfirmPromotion(1); err != nil {
		t.Fatal(err)
	}
	k, _ := store.LoadKeys()
	if k.RetiredKey == "" {
		t.Fatal("wrong-version confirmation must never delete the retired key")
	}
	// exact confirmation deletes it
	if err := store.ConfirmPromotion(2); err != nil {
		t.Fatal(err)
	}
	k, _ = store.LoadKeys()
	if k.RetiredKey != "" || k.RetiredVersion != 0 {
		t.Fatalf("promotion confirmation must delete the retired key: %+v", k)
	}
	if k.ActiveVersion != 2 {
		t.Fatal("active key must survive confirmation")
	}
}

// RotationKeys exposes exactly the pair the transcript proof needs.
func TestRotationKeysExposure(t *testing.T) {
	store := enrolledStore(t)
	active1, staged1, err := store.RotationKeys()
	if err != nil {
		t.Fatal(err)
	}
	if active1 == nil || staged1 != nil {
		t.Fatal("pre-rotation: active present, staged absent")
	}
	if _, err := store.StageRotationKey("nonce-a", 2); err != nil {
		t.Fatal(err)
	}
	_, staged2, err := store.RotationKeys()
	if err != nil {
		t.Fatal(err)
	}
	if staged2 == nil {
		t.Fatal("staged key must be exposed for transcript signing")
	}
}
