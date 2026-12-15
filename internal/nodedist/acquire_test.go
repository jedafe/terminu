package nodedist

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dlServer serves exactly the fixed <base>/<release>/<name> shape.
func dlServer(t *testing.T, release, name string, body []byte) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+release+"/"+name {
			http.Error(w, "not found", 404)
			return
		}
		w.Write(body)
	}))
}

func testStore(t *testing.T, srv *httptest.Server) *Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir, srv.URL, 10)
	if err != nil {
		t.Fatal(err)
	}
	s.TLSConfig = &tls.Config{InsecureSkipVerify: true} // test-only: trust is digest verification, not transport
	return s
}

// seedWithBody seeds the exact artifact the embedded-manifest stand-in
// would carry, returning the store plus the artifact metadata.
func seededStore(t *testing.T, srv *httptest.Server, release, name string, body []byte) (*Store, Artifact) {
	t.Helper()
	s := testStore(t, srv)
	sum := sha256.Sum256(body)
	a := Artifact{
		Name: name, Release: release, GOOS: "linux", GOARCH: "amd64",
		Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
		ControlProtocol: ProtoRange{Min: 1, Max: 1},
		HostProtocol:    ProtoRange{Min: 1, Max: 1},
	}
	seedRelease(t, s.Dir, release, name, body, nil)
	return s, a
}

func TestAcquireFromSeedNoDownload(t *testing.T) {
	body := []byte("seeded-binary")
	srv := dlServer(t, "v9.9.9", "terminu-node-linux-amd64", []byte("different-bytes"))
	defer srv.Close()
	s, _ := seededStore(t, srv, "v9.9.9", "terminu-node-linux-amd64", body)
	acq, err := s.Acquire(context.Background(), "terminu-node-linux-amd64", "v9.9.9")
	if err != nil {
		t.Fatalf("seed acquire: %v", err)
	}
	defer acq.File.Close()
	if acq.Source != "seed+cache" {
		t.Fatalf("source = %q — a verified seed must serve from cache without download", acq.Source)
	}
}

func TestAcquireUnavailableVersionRefuses(t *testing.T) {
	srv := dlServer(t, "v9.9.9", "terminu-node-linux-amd64", []byte("x"))
	defer srv.Close()
	s := testStore(t, srv)
	// nothing seeded, embedded manifest empty (dev build) — no trust path
	if _, err := s.Acquire(context.Background(), "terminu-node-linux-amd64", "v9.9.9"); err != ErrUnavailable {
		t.Fatalf("err = %v, want ErrUnavailable — dev build cannot invent trust", err)
	}
}

func TestDownloadVerificationRejectsDigestMismatch(t *testing.T) {
	// seed carries the trusted digest for DIFFERENT bytes than the server
	// returns — but seeded trust means cache hit, so simulate the download
	// path by corrupting the cached artifact after seeding
	good := []byte("correct-bytes")
	srv := dlServer(t, "v9.9.9", "terminu-node-linux-amd64", []byte("evil-bytes-instead"))
	defer srv.Close()
	s, _ := seededStore(t, srv, "v9.9.9", "terminu-node-linux-amd64", good)
	// corrupt the cached artifact — acquisition must notice and fall to
	// download, which then fails verification against the trusted digest
	if err := os.WriteFile(filepath.Join(s.Dir, "v9.9.9", "terminu-node-linux-amd64"), []byte("corrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := s.Acquire(context.Background(), "terminu-node-linux-amd64", "v9.9.9")
	if err == nil {
		t.Fatal("download serving wrong bytes must fail verification")
	}
	if !strings.Contains(err.Error(), "digest") && !strings.Contains(err.Error(), "size") {
		t.Fatalf("failure must be verification-shaped: %v", err)
	}
}

func TestDownloadHappyPathEntersCache(t *testing.T) {
	body := []byte("real-artifact-bytes-here")
	srv := dlServer(t, "v9.9.9", "terminu-node-linux-amd64", body)
	defer srv.Close()
	s, _ := seededStore(t, srv, "v9.9.9", "terminu-node-linux-amd64", body)
	// remove the cached artifact but keep release.json+sidecar — the
	// trusted digest still comes from the seed metadata, bytes must
	// download and verify
	if err := os.Remove(filepath.Join(s.Dir, "v9.9.9", "terminu-node-linux-amd64")); err != nil {
		t.Fatal(err)
	}
	acq, err := s.Acquire(context.Background(), "terminu-node-linux-amd64", "v9.9.9")
	if err != nil {
		t.Fatalf("download acquire: %v", err)
	}
	defer acq.File.Close()
	if acq.Source != "seed+download" {
		t.Fatalf("source = %q", acq.Source)
	}
	// cache index now records the central-downloaded release
	idx, err := s.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if !idx["v9.9.9"] {
		t.Fatal("downloaded release must enter the eviction index")
	}
}

func TestEvictionNeverTouchsOperatorSeeds(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir, "https://example.com/dl", 1)
	if err != nil {
		t.Fatal(err)
	}
	// operator-provisioned release — never in the index
	seedRelease(t, s.Dir, "v-seed", "terminu-node-linux-amd64", []byte("seed"), nil)
	// two central-downloaded releases — one beyond the bound
	for _, r := range []string{"v-dl-1", "v-dl-2"} {
		seedRelease(t, s.Dir, r, "terminu-node-linux-amd64", []byte("dl"+r), nil)
	}
	idx := map[string]bool{"v-dl-1": true, "v-dl-2": true}
	s.evict(idx)
	if _, err := os.Stat(filepath.Join(s.Dir, "v-seed")); err != nil {
		t.Fatal("operator seed must never be auto-evicted")
	}
	count := 0
	for _, r := range []string{"v-dl-1", "v-dl-2"} {
		if _, err := os.Stat(filepath.Join(s.Dir, r)); err == nil {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("downloaded releases after eviction = %d, want 1", count)
	}
}

func TestListArtifactsProjection(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir, "https://example.com/dl", 10)
	if err != nil {
		t.Fatal(err)
	}
	seedRelease(t, s.Dir, "v1.1.0", "terminu-node-linux-amd64", []byte("body"), nil)
	artifacts, degraded, err := s.ListArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) != 1 {
		t.Fatalf("artifacts = %+v", artifacts)
	}
	if len(degraded) != 0 {
		t.Fatalf("clean seed must not degrade: %v", degraded)
	}
	// dev build carries no embedded artifacts — seed-only list
	_ = json.Marshal
}
