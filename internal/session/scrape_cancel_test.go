// Ref: .teos/sections/08-infrastructure-view.md — remote detection.
// Regression: the scrape loop's mutation/deletion revalidation must drop
// the multiplexed transport only for genuine endpoint evidence. Its own
// teardown cancellation is not endpoint evidence — treating it as such
// killed healthy shared transports (and, in the re-track race, live
// sessions) whenever the last session on a profile untracked mid-scrape.
package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/conn/conntest"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/secrets"
)

type revalidateRig struct {
	sc   *scraper
	cm   *conn.Manager
	q    *gen.Queries
	row  gen.SshProfile
	cp   conn.Profile
	sshd *conntest.Server
}

func newRevalidateRig(t *testing.T) *revalidateRig {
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
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 64, QuiescenceMS: 80, ScanBottomRows: 12,
		MaxSessions: 4, SSHPSIntervalSec: 1,
	}, q, NewEventBus())
	m.SetSSH(cm)
	m.SetBroker(broker.New(q))
	t.Cleanup(m.CloseAll)

	cp := scrapeConnProfile(row)
	// Establish the multiplexed transport — the invariant under test is
	// that only endpoint evidence ever disturbs it.
	if _, err := cm.Connect(ctx, cp); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if st, _ := cm.State(cp.ID); st != conn.StateConnected {
		t.Fatalf("precondition: state %s, want connected", st)
	}
	return &revalidateRig{sc: newScraper(m), cm: cm, q: q, row: row, cp: cp, sshd: sshd}
}

func (r *revalidateRig) state() conn.ConnState {
	st, _ := r.cm.State(r.cp.ID)
	return st
}

// The exact shape untrack produces: the loop context already dead while
// a scrape cycle is still in flight. Cancellation is loop bookkeeping —
// never endpoint evidence — so the transport must survive untouched.
func TestRevalidateCancelledContextNeverDrops(t *testing.T) {
	r := newRevalidateRig(t)
	deadCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if r.sc.revalidateEndpoint(deadCtx, r.cp, r.row.ID) {
		t.Fatal("cancelled revalidation should refuse the probe cycle")
	}
	if st := r.state(); st != conn.StateConnected {
		t.Fatalf("state after cancelled revalidation = %s, want connected — teardown cancellation killed a healthy transport", st)
	}
}

// Positive control in both directions: genuine deletion and genuine
// endpoint mutation are exactly the evidence the boundary exists for.
func TestRevalidateDeletionAndMutationDrop(t *testing.T) {
	ctx := context.Background()

	t.Run("deletion drops", func(t *testing.T) {
		r := newRevalidateRig(t)
		if err := r.q.DeleteSSHProfile(ctx, r.row.ID); err != nil {
			t.Fatalf("delete profile: %v", err)
		}
		if r.sc.revalidateEndpoint(ctx, r.cp, r.row.ID) {
			t.Fatal("deleted profile should refuse the probe cycle")
		}
		if st := r.state(); st == conn.StateConnected {
			t.Fatalf("state after deletion = %s, want dropped — mutation boundary not enforced", st)
		}
	})

	t.Run("endpoint mutation drops", func(t *testing.T) {
		r := newRevalidateRig(t)
		if err := r.q.UpdateSSHProfile(ctx, gen.UpdateSSHProfileParams{
			ID: r.row.ID, Name: r.row.Name, Host: r.row.Host, Port: r.row.Port,
			User: "rotated-user", AuthKind: r.row.AuthKind, SecretRef: r.row.SecretRef,
			Shell: r.row.Shell,
		}); err != nil {
			t.Fatalf("mutate endpoint: %v", err)
		}
		if r.sc.revalidateEndpoint(ctx, r.cp, r.row.ID) {
			t.Fatal("mutated endpoint should refuse the probe cycle")
		}
		if st := r.state(); st == conn.StateConnected {
			t.Fatalf("state after endpoint mutation = %s, want dropped — pre-mutation machine would be probed", st)
		}
	})

	t.Run("unchanged endpoint survives", func(t *testing.T) {
		r := newRevalidateRig(t)
		if !r.sc.revalidateEndpoint(ctx, r.cp, r.row.ID) {
			t.Fatal("unchanged endpoint should allow the probe cycle")
		}
		if st := r.state(); st != conn.StateConnected {
			t.Fatalf("state after clean revalidation = %s, want connected", st)
		}
	})
}
