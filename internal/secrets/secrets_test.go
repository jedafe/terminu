package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testKey(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	key := testKey(t)
	s, err := Open(path, key)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !s.Enabled() {
		t.Fatal("store with a key must be enabled")
	}
	ref, err := s.Put([]byte("ssh-private-key-material"))
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if !strings.HasPrefix(ref, "sec_") {
		t.Fatalf("ref %q lacks the opaque prefix shape", ref)
	}
	if !s.Has(ref) {
		t.Fatal("Has false for a stored ref")
	}
	got, err := s.Get(ref)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(got) != "ssh-private-key-material" {
		t.Fatalf("round trip mismatch: %q", got)
	}

	// Reopen: persistence must survive process boundaries.
	s2, err := Open(path, key)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, err = s2.Get(ref)
	if err != nil {
		t.Fatalf("get after reopen: %v", err)
	}
	if string(got) != "ssh-private-key-material" {
		t.Fatalf("round trip after reopen mismatch: %q", got)
	}

	// The value must never appear in the file bytes themselves.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ssh-private-key-material") {
		t.Fatal("plaintext secret material present in the store file")
	}

	if err := s2.Delete(ref); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if s2.Has(ref) {
		t.Fatal("Has true after delete")
	}
	if _, err := s2.Get(ref); !errors.Is(err, ErrUnknownRef) {
		t.Fatalf("get after delete = %v, want ErrUnknownRef", err)
	}
	if err := s2.Delete(ref); err != nil {
		t.Fatalf("double delete must be a no-op, got %v", err)
	}
}

func TestMissingKeyWithExistingSecretsFailsHonestly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	key := testKey(t)
	s, err := Open(path, key)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := s.Put([]byte("material")); err != nil {
		t.Fatalf("put: %v", err)
	}
	// Reopening without the key must fail rather than drop the secrets.
	if _, err := Open(path, ""); !errors.Is(err, ErrNoKey) {
		t.Fatalf("open without key = %v, want ErrNoKey", err)
	}
}

func TestWrongKeyFailsAtOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	s, err := Open(path, testKey(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := s.Put([]byte("material")); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := Open(path, testKey(t)); !errors.Is(err, ErrBadKey) {
		t.Fatalf("open with wrong key = %v, want ErrBadKey", err)
	}
}

func TestMalformedKeyRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	for _, bad := range []string{"not-base64!!!", base64.StdEncoding.EncodeToString([]byte("too short"))} {
		if _, err := Open(path, bad); !errors.Is(err, ErrBadKey) {
			t.Fatalf("open with malformed key %q = %v, want ErrBadKey", bad, err)
		}
	}
}

func TestDisabledStoreRefusesPutButOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	s, err := Open(path, "")
	if err != nil {
		t.Fatalf("disabled open must succeed for a missing file: %v", err)
	}
	if s.Enabled() {
		t.Fatal("store without a key must not be enabled")
	}
	if _, err := s.Put([]byte("x")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("put without key = %v, want ErrNoKey", err)
	}
	if _, err := s.Get("sec_anything"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("get without key = %v, want ErrNoKey", err)
	}
}

func TestStoreFilePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	s, err := Open(path, testKey(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := s.Put([]byte("material")); err != nil {
		t.Fatalf("put: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("store file mode = %o, want 600", perm)
	}
}

func TestRefsListsMetadataOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	s, err := Open(path, testKey(t))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ref1, _ := s.Put([]byte("one"))
	ref2, _ := s.Put([]byte("two"))
	refs := s.Refs()
	if len(refs) != 2 {
		t.Fatalf("refs = %v, want 2 entries", refs)
	}
	seen := map[string]bool{}
	for _, r := range refs {
		seen[r] = true
	}
	if !seen[ref1] || !seen[ref2] {
		t.Fatalf("refs %v missing %s or %s", refs, ref1, ref2)
	}
}

// A store carrying entries but no sentinel is corruption, not a
// wrong-key case — the open must fail honestly, never panic.
func TestEntriesWithoutSentinelFailsHonestly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	key := testKey(t)
	s, err := Open(path, key)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := s.Put([]byte("x")); err != nil {
		t.Fatalf("put: %v", err)
	}
	// Strip the sentinel by hand — the corruption shape the guard exists for.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc, "check")
	out, _ := json.Marshal(doc)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Open(path, key)
	if err == nil {
		t.Fatal("sentinel-less store with entries opened cleanly")
	}
	if !errors.Is(err, ErrBadKey) {
		t.Fatalf("err = %v, want ErrBadKey classification", err)
	}
}

// TestKeyRotationLifecycle is the rotation evidence end-to-end: entries
// written under key A survive rotation onto key B byte-exact, the old
// key stops opening the store, the rotation is idempotent against a
// forgotten ROTATE_FROM, and a wrong source key fails honestly with
// nothing rewritten.
func TestKeyRotationLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	keyA := testKey(t)
	keyB := testKey(t)

	s, err := Open(path, keyA)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	ref1, err := s.Put([]byte("first-secret-material"))
	if err != nil {
		t.Fatal(err)
	}
	ref2, err := s.Put([]byte("second-secret-material"))
	if err != nil {
		t.Fatal(err)
	}

	// Rotate A → B.
	s2, rotated, err := OpenWithRotation(path, keyB, keyA)
	if err != nil {
		t.Fatalf("rotation open: %v", err)
	}
	if !rotated {
		t.Fatal("rotation with a populated store must report rotated=true")
	}
	got1, err := s2.Get(ref1)
	if err != nil || string(got1) != "first-secret-material" {
		t.Fatalf("ref1 after rotation: %q %v", got1, err)
	}
	got2, err := s2.Get(ref2)
	if err != nil || string(got2) != "second-secret-material" {
		t.Fatalf("ref2 after rotation: %q %v", got2, err)
	}

	// The old key no longer opens the store; the new one does — proof
	// the reseal happened rather than a bookkeeping lie.
	if _, err := Open(path, keyA); !errors.Is(err, ErrBadKey) {
		t.Fatalf("old key after rotation: err %v, want ErrBadKey", err)
	}
	if _, err := Open(path, keyB); err != nil {
		t.Fatalf("new key must open the rotated store: %v", err)
	}

	// Idempotency: the operator forgets to unset ROTATE_FROM — the next
	// boot answers the new key already and must boot fine, unrotated.
	s3, rotatedAgain, err := OpenWithRotation(path, keyB, keyA)
	if err != nil {
		t.Fatalf("forgotten-pair boot must succeed: %v", err)
	}
	if rotatedAgain {
		t.Fatal("already-rotated store must not report a second rotation")
	}
	if got, _ := s3.Get(ref1); string(got) != "first-secret-material" {
		t.Fatal("entries must survive the idempotent re-open untouched")
	}

	// The artifact is self-evidencing: exactly one rotation record with
	// the entry count — forensic truth independent of the audit trail,
	// and the idempotent re-open must NOT have appended a phantom second.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct {
		Rotations []struct {
			At      string `json:"at"`
			Entries int    `json:"entries"`
		} `json:"rotations"`
	}
	if err := json.Unmarshal(data, &disk); err != nil {
		t.Fatal(err)
	}
	if len(disk.Rotations) != 1 {
		t.Fatalf("rotation records = %d, want exactly 1 — no phantom entries from the idempotent re-open", len(disk.Rotations))
	}
	if disk.Rotations[0].Entries != 2 {
		t.Fatalf("rotation record entries = %d, want 2", disk.Rotations[0].Entries)
	}
	if disk.Rotations[0].At == "" {
		t.Fatal("rotation record carries no timestamp")
	}
	if strings.Contains(string(data), "first-secret-material") {
		t.Fatal("plaintext in the store file — the reseal must never leak")
	}
}

func TestRotationWrongSourceKeyFailsHonestly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	keyA := testKey(t)
	s, err := Open(path, keyA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put([]byte("material")); err != nil {
		t.Fatal(err)
	}
	// Neither the new key nor the claimed source key opens the store.
	_, _, err = OpenWithRotation(path, testKey(t), testKey(t))
	if err == nil {
		t.Fatal("rotation with a wrong source key must fail")
	}
	// And nothing was rewritten: the real key still opens everything.
	if _, err := Open(path, keyA); err != nil {
		t.Fatalf("failed rotation must leave the store untouched: %v", err)
	}
}

func TestRotationValidationShapes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.json")
	keyA, keyB := testKey(t), testKey(t)
	if _, _, err := OpenWithRotation(path, "", keyA); err == nil {
		t.Fatal("rotation without a target key must fail")
	}
	if _, _, err := OpenWithRotation(path, keyA, keyA); err == nil {
		t.Fatal("rotation onto the same key must fail")
	}
	// Empty store, nothing to rotate: valid no-op booting under the new key.
	s, rotated, err := OpenWithRotation(path, keyB, keyA)
	if err != nil {
		t.Fatalf("empty-store rotation must boot fine: %v", err)
	}
	if rotated {
		t.Fatal("empty store has nothing to rotate")
	}
	ref, err := s.Put([]byte("post-rotation-write"))
	if err != nil {
		t.Fatalf("put after empty rotation must use the new key: %v", err)
	}
	if _, err := Open(path, keyB); err != nil {
		t.Fatal("post-rotation writes must answer the new key")
	}
	if got, _ := s.Get(ref); string(got) != "post-rotation-write" {
		t.Fatal("round-trip after empty rotation broken")
	}
}
