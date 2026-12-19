//go:build linux

// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — the SSH
// evidence path's integration proof. The fixture allocates real kernel
// PTYs and execs through the host's real /bin/sh, so the invocation-time
// probes read genuine process-table and line-discipline truth — nothing
// here is fixture-shaped evidence. Correlation uniqueness on the shared
// table comes from the per-test shell path, exactly as the scrape
// integration tests establish.
package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/conn/conntest"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/secrets"
)

type sshIctxRig struct {
	m    *Manager
	row  gen.SshProfile
	sshd *conntest.Server
}

func newSSHIctxRig(t *testing.T) *sshIctxRig {
	t.Helper()
	ctx := context.Background()
	sshd := conntest.NewServer(t)
	sshd.SetPassword("correct-pw")
	sshd.Start(t)
	t.Cleanup(sshd.Close)

	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	q := gen.New(d)

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	store, err := secrets.Open(filepath.Join(dir, "secrets.json"), base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatalf("secrets: %v", err)
	}
	ref, err := store.Put([]byte("correct-pw"))
	if err != nil {
		t.Fatalf("secret put: %v", err)
	}

	host, port := sshd.Addr()
	trust := conn.NewTrustStore(filepath.Join(dir, "known_hosts"))
	if err := trust.Trust(conn.NormalizeHostPort(host, port), sshd.HostKey(), false); err != nil {
		t.Fatalf("trust: %v", err)
	}
	cm := conn.NewManager(store, trust, conn.Config{
		ConnectTimeout: 3 * time.Second, Keepalive: 2 * time.Second,
	}, nil)

	row, err := q.CreateSSHProfile(ctx, gen.CreateSSHProfileParams{
		Name: "target", Host: host, Port: int64(port), User: "operator",
		AuthKind: "password", SecretRef: sql.NullString{String: ref, Valid: true},
		Shell: "/bin/sh",
	})
	if err != nil {
		t.Fatalf("profile row: %v", err)
	}

	m := NewManager(&config.Config{
		DataDir: dir, LocalTargetMode: "container", PromptActions: "on",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12,
		MaxSessions: 4, SSHPSIntervalSec: 1, SSHInsertProbeTimeoutMS: 3000,
	}, q, NewEventBus())
	m.SetSSH(cm)
	m.SetBroker(broker.New(q))
	t.Cleanup(m.CloseAll)
	return &sshIctxRig{m: m, row: row, sshd: sshd}
}

// uniqShell links the host shell under a per-test unique path — the
// correlation-uniqueness discipline the scrape integration tests
// established for the shared kernel process table.
func uniqShell(t *testing.T) string {
	t.Helper()
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	link := filepath.Join(t.TempDir(), "sh"+hex.EncodeToString(b[:]))
	if err := os.Symlink("/bin/sh", link); err != nil {
		t.Fatalf("shell link: %v", err)
	}
	return link
}

// uniqNamedShell links one shell under a per-test unique directory while
// preserving the basename the shell-editing classifier must see — zsh
// ZLE and bash readline are keyed by the real shell name, not by the
// correlation-uniqueness wrapper.
func uniqNamedShell(t *testing.T, target, name string) string {
	t.Helper()
	link := filepath.Join(t.TempDir(), name)
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("shell link: %v", err)
	}
	return link
}

func (r *sshIctxRig) spawn(t *testing.T) *ptySession {
	t.Helper()
	return r.spawnShell(t, uniqShell(t))
}

func (r *sshIctxRig) spawnShell(t *testing.T, shell string) *ptySession {
	t.Helper()
	rec, err := r.m.Spawn(context.Background(), domain.SpawnRequest{
		Target: "ssh:" + strconv64(r.row.ID), Name: "ssh-ictx", Shell: shell,
		Cols: 100, Rows: 30,
	})
	if err != nil {
		t.Fatalf("spawn ssh: %v", err)
	}
	t.Cleanup(func() { _ = r.m.Kill(context.Background(), rec.ID) })
	s, err := r.m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	return s
}

func strconv64(v int64) string {
	return strconv.FormatInt(v, 10)
}

// The flagship SSH proof: an interactive remote shell execs cat — a
// canonical reader — and invocation-time probes across the wire resolve
// the binding, the terminal, and the line discipline exactly. The class
// is the structural-safety one, reached through evidence that never
// touched a cache.
func TestInputContextSSHCanonicalReader(t *testing.T) {
	rig := newSSHIctxRig(t)
	s := rig.spawn(t)
	// let the remote shell reach its prompt, then exec cat — input into
	// the session rides the ordinary input path, exactly as an operator's
	time.Sleep(500 * time.Millisecond)
	if err := s.Write([]byte("cat\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitClass(t, s, inserttext.ClassCanonicalInput, "")
}

// The negative half: a raw-mode non-shell reader must deny through the
// same probe chain — proof the termios evidence is real and not a
// defaulted positive.
func TestInputContextSSHRawReaderDenies(t *testing.T) {
	rig := newSSHIctxRig(t)
	s := rig.spawn(t)
	time.Sleep(500 * time.Millisecond)
	if err := s.Write([]byte("python3 -c 'import tty,sys; tty.setraw(0); sys.stdin.read(1)'\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitClass(t, s, "", inserttext.DenyForegroundNotShell)
}

// SSH shell-line-editing matrix proof: the same raw-with-echo-suppressed
// interactive-shell shape measured locally must classify through fresh
// brokered endpoint probes, never cached detection state. The fixtures
// run in per-test unique directories so ps correlation stays unambiguous
// while the basename remains the real shell name the taxonomy keys on.
func TestInputContextSSHShellLineEditing(t *testing.T) {
	// zsh is the unambiguous matrix proof here. bash carries the same
	// taxonomy locally, but this host already runs ambient `/bin/bash -l`
	// sessions; SSH correlation intentionally refuses that ambiguous shape
	// rather than binding the wrong terminal.
	rig := newSSHIctxRig(t)
	s := rig.spawnShell(t, uniqNamedShell(t, "/bin/zsh", "zsh"))
	awaitClass(t, s, inserttext.ClassShellLineEditing, "")
}
