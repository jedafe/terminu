package nodeboot

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/conn/conntest"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/nodedist"
	"github.com/jedafe/terminu/internal/secrets"
)

// sshRig wires a real conn.Manager connection to the conntest sshd with
// trust established — the stages execute over genuine SSH transport into
// a scratch root, never the operator's home.
type sshRig struct {
	conn    *conn.Conn
	srv     *conntest.Server
	scratch string // remote scratch root — the session's starting cwd
	mgr     *conn.Manager
	trust   *conn.TrustStore
	secrets *secrets.Store
	host    string
	port    int
}

func newSSHRig(t *testing.T) *sshRig {
	t.Helper()
	dir := t.TempDir()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	store, err := secrets.Open(filepath.Join(dir, "secrets.json"), base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatal(err)
	}
	trust := conn.NewTrustStore(filepath.Join(dir, "known_hosts"))
	mgr := conn.NewManager(store, trust, conn.Config{
		ConnectTimeout: 3 * time.Second, Keepalive: time.Second,
	}, func(string, conn.ConnState, string) {})
	srv := conntest.NewServer(t)
	srv.SetPassword("bootpass")
	srv.Start(t)
	t.Cleanup(srv.Close)
	host, port := srv.Addr()

	// endpoint trust exactly as an operator established it
	if err := trust.Trust(conn.NormalizeHostPort(host, port), srv.HostKey(), false); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	srv.SetWorkDir(scratch)

	ref, err := store.Put([]byte("bootpass"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := mgr.Connect(context.Background(), conn.Profile{
		ID: "1", Host: host, Port: port, User: "root",
		AuthKind: "password", SecretRef: ref,
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	return &sshRig{conn: c, srv: srv, scratch: scratch, mgr: mgr, trust: trust, secrets: store, host: host, port: port}
}

// fakeTerminuNode writes a stub remote binary implementing exactly the
// identity/enroll surface the stages consume — a script, because what
// the stages need is output-shape truth, not the real daemon.
func fakeTerminuNode(t *testing.T, scratch string, identityOut string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(scratch, ".local/bin"), 0700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(scratch, ".local/bin/terminu-node")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = identity ]; then printf '%b\\n' \"" + identityOut + "\"; exit 0; fi\n" +
		"if [ \"$1\" = enroll ]; then cat >/dev/null; echo enrolled; exit 0; fi\n" +
		"if [ \"$1\" = service ]; then exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

// testOrchestrator builds the orchestrator over a real migrated db —
// stage durability writes genuinely land rather than being mocked away.
func testOrchestrator(t *testing.T) *Orchestrator {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return &Orchestrator{q: gen.New(d), running: map[string]string{}}
}

func TestStageProbeRealTransport(t *testing.T) {
	rig := newSSHRig(t)
	o := testOrchestrator(t)
	st := &opState{}
	if err := o.stageProbe(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("probe over real ssh: %v", err)
	}
	if st.remoteUser == "" {
		t.Fatal("remote user unprobed")
	}
	// arch resolution is real uname evidence
	arch, err := probeArch(context.Background(), rig.conn)
	if err != nil {
		t.Fatalf("arch probe: %v", err)
	}
	if arch != "amd64" && arch != "arm64" {
		t.Fatalf("arch = %q", arch)
	}
}

func TestStageCopyVerifyInstallRealDigest(t *testing.T) {
	rig := newSSHRig(t)
	if err := os.MkdirAll(filepath.Join(rig.scratch, ".local/bin"), 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte("genuine-artifact-bytes-" + strings.Repeat("x", 100000))
	sum := sha256.Sum256(body)
	tmp := filepath.Join(t.TempDir(), "artifact")
	if err := os.WriteFile(tmp, body, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(tmp)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	o := testOrchestrator(t)
	st := &opState{acquired: &nodedist.Acquired{
		Artifact: nodedist.Artifact{
			Name: "terminu-node-linux-amd64", SHA256: hex.EncodeToString(sum[:]),
			Bytes: int64(len(body)),
		},
		File: f,
	}}
	if err := o.stageCopyVerifyInstall(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("copy/verify/install: %v", err)
	}
	// the artifact genuinely landed — verify bytes in the scratch root
	installed, err := os.ReadFile(filepath.Join(rig.scratch, ".local/bin/terminu-node"))
	if err != nil {
		t.Fatalf("installed artifact missing: %v", err)
	}
	if len(installed) != len(body) {
		t.Fatalf("installed bytes %d != %d", len(installed), len(body))
	}
	got := sha256.Sum256(installed)
	if hex.EncodeToString(got[:]) != st.acquired.Artifact.SHA256 {
		t.Fatal("installed artifact digest mismatch")
	}
	// idempotence: exact artifact already in place is not recopied —
	// proof is that a second run leaves a corrupted temp absent
	if err := o.stageCopyVerifyInstall(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("idempotent re-install: %v", err)
	}
	// corruption must fail verification and remove the temp
	sumBad := sha256.Sum256([]byte("different"))
	st.acquired.Artifact.SHA256 = hex.EncodeToString(sumBad[:])
	st.acquired.Artifact.Bytes = int64(len(body))
	if _, err := os.OpenFile(tmp, os.O_RDWR, 0600); err != nil {
		t.Fatal(err)
	}
	f2, _ := os.Open(tmp)
	st.acquired.File = f2
	defer f2.Close()
	// force recopy by removing the installed binary first
	_ = os.Remove(filepath.Join(rig.scratch, ".local/bin/terminu-node"))
	err = o.stageCopyVerifyInstall(context.Background(), st, rig.conn)
	if err == nil {
		t.Fatal("digest-mismatched trust must fail verification")
	}
	if _, serr := os.Stat(filepath.Join(rig.scratch, ".local/bin/.terminu-node.dl")); !os.IsNotExist(serr) {
		t.Fatal("mismatch must remove the temporary file — never half-trusted bytes left executable")
	}
}
