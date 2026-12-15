package nodedist

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// seedRelease writes one operator-provisioned release directory.
func seedRelease(t *testing.T, dir, release, name string, body []byte, mutateMeta func(*Manifest)) {
	t.Helper()
	rel := filepath.Join(dir, release)
	if err := os.MkdirAll(rel, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rel, name), body, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if err := os.WriteFile(filepath.Join(rel, name+".sha256"),
		[]byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := Manifest{Release: release, Artifacts: []Artifact{{
		Name: name, GOOS: "linux", GOARCH: "amd64",
		Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:]),
		ControlProtocol: ProtoRange{Min: 1, Max: 1},
		HostProtocol:    ProtoRange{Min: 1, Max: 1},
	}}}
	if mutateMeta != nil {
		mutateMeta(&m)
	}
	buf, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(rel, releaseMeta), buf, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSeedVerificationHappyPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte("fake-node-binary-bytes")
	seedRelease(t, dir, "v1.1.0", "terminu-node-linux-amd64", body, nil)
	seed := scanRelease(dir, "v1.1.0")
	if len(seed.Degraded) != 0 {
		t.Fatalf("valid seed degraded: %v", seed.Degraded)
	}
	if len(seed.Artifacts) != 1 || seed.Artifacts[0].Release != "v1.1.0" {
		t.Fatalf("artifacts = %+v", seed.Artifacts)
	}
}

func TestSeedDigestMismatchExcluded(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	seedRelease(t, dir, "v1.1.0", "terminu-node-linux-amd64", []byte("original"), nil)
	// tamper with the artifact after seeding
	if err := os.WriteFile(filepath.Join(dir, "v1.1.0", "terminu-node-linux-amd64"), []byte("tampered!"), 0600); err != nil {
		t.Fatal(err)
	}
	seed := scanRelease(dir, "v1.1.0")
	if len(seed.Artifacts) != 0 {
		t.Fatal("tampered artifact must be excluded")
	}
	if len(seed.Degraded) == 0 {
		t.Fatal("exclusion must carry degradation evidence")
	}
}

func TestSeedMissingProtocolRangesExcluded(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	seedRelease(t, dir, "v1.1.0", "terminu-node-linux-amd64", []byte("body"), func(m *Manifest) {
		m.Artifacts[0].ControlProtocol = ProtoRange{}
	})
	seed := scanRelease(dir, "v1.1.0")
	if len(seed.Artifacts) != 0 {
		t.Fatal("rangeless metadata must exclude — upgrade compatibility cannot be applied")
	}
}

func TestSeedSidecarDisagreementExcluded(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	seedRelease(t, dir, "v1.1.0", "terminu-node-linux-amd64", []byte("body"), func(m *Manifest) {
		m.Artifacts[0].SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	})
	seed := scanRelease(dir, "v1.1.0")
	if len(seed.Artifacts) != 0 {
		t.Fatal("sidecar/manifest disagreement must exclude — never silent preference")
	}
}

func TestDirOwnershipTrustRoot(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0770); err != nil {
		t.Fatal(err)
	}
	if err := VerifyDirOwnership(dir); err == nil {
		t.Fatal("group-accessible distribution directory must be untrusted")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := VerifyDirOwnership(dir); err != nil {
		t.Fatalf("tight directory must verify: %v", err)
	}
}

func TestBaseURLValidation(t *testing.T) {
	for _, bad := range []string{
		"http://example.com/x",       // plain HTTP never
		"https://user@example.com/x", // userinfo
		"https://example.com/x?q=1",  // query
		"https://example.com/x#frag", // fragment
		"not a url",
	} {
		if _, err := New(t.TempDir(), bad, 10); err == nil {
			t.Fatalf("base %q must refuse", bad)
		}
	}
	if _, err := New(t.TempDir(), "https://example.com/releases", 10); err != nil {
		t.Fatalf("clean HTTPS base must accept: %v", err)
	}
	fmt.Println()
}
