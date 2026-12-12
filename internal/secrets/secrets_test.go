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
