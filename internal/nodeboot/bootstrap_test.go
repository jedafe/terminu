package nodeboot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/nodedist"
)

// bootRig assembles the full orchestrator dependency graph over the ssh
// rig — validation proofs exercise real profile rows, real trust state,
// real enrollment minting, never mocks of the trust layer.
type bootRig struct {
	*sshRig
	o       *Orchestrator
	q       *gen.Queries
	distDir string
}

func mkdir0700(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
}

// seedDistArtifact operator-provisions one release — the artifact bytes
// are arbitrary; the verification chain is what matters.
func seedDistArtifact(t *testing.T, distDir, release string) {
	t.Helper()
	body := []byte("test-artifact-bytes")
	rel := filepath.Join(distDir, release)
	mkdir0700(t, rel)
	name := "terminu-node-linux-amd64"
	if err := os.WriteFile(filepath.Join(rel, name), body, 0600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	if err := os.WriteFile(filepath.Join(rel, name+".sha256"),
		[]byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := map[string]any{"release": release, "artifacts": []map[string]any{{
		"name": name, "release": release, "goos": "linux", "goarch": "amd64",
		"bytes": len(body), "sha256": hex.EncodeToString(sum[:]),
		"control_protocol": map[string]int{"min": 1, "max": 1},
		"host_protocol":    map[string]int{"min": 1, "max": 1},
	}}}
	buf, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(rel, "release.json"), buf, 0600); err != nil {
		t.Fatal(err)
	}
}

func newBootRig(t *testing.T, seedArtifact bool) *bootRig {
	t.Helper()
	rig := newSSHRig(t)
	dir := t.TempDir()
	d, err := db.Open(context.Background(), filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	q := gen.New(d)
	cfg := &config.Config{
		PublicURL:               "https://central.test",
		NodeEnrollTTLSec:        900,
		NodeEnrollMaxTTLSec:     86400,
		NodeBootstrapTimeoutSec: 30,
	}
	nodes := nodecentral.New(cfg, q, d)
	t.Cleanup(nodes.Close)

	distDir := filepath.Join(dir, "dist")
	mkdir0700(t, distDir)
	dist, err := nodedist.New(distDir, "https://unused.example.test/dl", 10)
	if err != nil {
		t.Fatal(err)
	}
	if seedArtifact {
		seedDistArtifact(t, distDir, "v9.9.9")
	}
	o := New(q, rig.mgr, dist, nodes, nil, cfg)
	return &bootRig{sshRig: rig, o: o, q: q, distDir: distDir}
}

func (r *bootRig) seedProfile(t *testing.T) int64 {
	t.Helper()
	ref, err := r.secrets.Put([]byte("bootpass"))
	if err != nil {
		t.Fatal(err)
	}
	params := genCreateProfile(rig0host(r), rig0port(r))
	params.SecretRef = sqlNullString(ref)
	row, err := r.q.CreateSSHProfile(context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func rig0host(r *bootRig) string { return r.host }
func rig0port(r *bootRig) int    { return r.port }

func TestBootstrapUntrustedEndpointRefuses(t *testing.T) {
	rig := newBootRig(t, true)
	// a profile for an endpoint that was never trusted — trust for the
	// rig's real endpoint does not transfer to any other host:port
	ref, serr := rig.secrets.Put([]byte("irrelevant"))
	if serr != nil {
		t.Fatal(serr)
	}
	params := genCreateProfile("192.0.2.1", 22) // TEST-NET-1 — never dialed, never trusted
	params.SecretRef = sqlNullString(ref)
	row, err := rig.q.CreateSSHProfile(context.Background(), params)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rig.o.Bootstrap(context.Background(), BootstrapRequest{
		SSHProfileID: row.ID, ArtifactVersion: "v9.9.9",
	})
	if err == nil {
		t.Fatal("untrusted endpoint must refuse — trust precedes mutation")
	}
	if !containsStr(err.Error(), "trust") {
		t.Fatalf("refusal must be trust-shaped: %v", err)
	}
}

func TestBootstrapUnavailableArtifactRefuses(t *testing.T) {
	rig := newBootRig(t, false) // nothing seeded — no trust path exists
	pid := rig.seedProfile(t)
	_, err := rig.o.Bootstrap(context.Background(), BootstrapRequest{
		SSHProfileID: pid, ArtifactVersion: "v9.9.9",
	})
	if err == nil {
		t.Fatal("unavailable artifact version must refuse at validation, not mid-operation")
	}
	if !containsStr(err.Error(), "unavailable") {
		t.Fatalf("refusal must be availability-shaped: %v", err)
	}
}

func TestBootstrapSerializationConflict(t *testing.T) {
	rig := newBootRig(t, true)
	pid := rig.seedProfile(t)
	// first bootstrap commits and starts executing — the serialization
	// evidence is durable-active state plus the live lock
	opID, err := rig.o.Bootstrap(context.Background(), BootstrapRequest{
		SSHProfileID: pid, ArtifactVersion: "v9.9.9",
	})
	if err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	if opID == "" {
		t.Fatal("op id missing")
	}
	// concurrent attempt for the same endpoint conflicts honestly
	_, err = rig.o.Bootstrap(context.Background(), BootstrapRequest{
		SSHProfileID: pid, ArtifactVersion: "v9.9.9",
	})
	if err != ErrEndpointBusy {
		t.Fatalf("concurrent same-endpoint bootstrap must conflict, got %v", err)
	}
	// the durable row exists with endpoint snapshot evidence
	op, qerr := rig.q.GetNodeOp(context.Background(), opID)
	if qerr != nil {
		t.Fatal(qerr)
	}
	if op.EndpointHost != rig.host || op.EndpointUser != "root" {
		t.Fatalf("endpoint snapshot = %s@%s", op.EndpointUser, op.EndpointHost)
	}
	if op.HostKeyFp == "" {
		t.Fatal("host-key fingerprint snapshot missing — confirmation evidence must be durable")
	}
	fmt.Println()
}
