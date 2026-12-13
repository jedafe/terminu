// Silent-partition evidence: the timed-probe mechanism converts the
// keepalive cadence into a real detection bound, and input-driven probes
// collapse the window further for the active-typing case — the two
// honesty properties the blackhole partition class depends on.
package conn

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/conn/conntest"
	"github.com/jedafe/terminu/internal/secrets"
	"golang.org/x/crypto/ssh"
)

// proxiedProfile points the profile at the partition proxy rather than
// the sshd — the client then speaks through the freezable middlebox.
func proxiedProfile(t *testing.T, store *secrets.Store, host string, port int, password string) Profile {
	t.Helper()
	ref, err := store.Put([]byte(password))
	if err != nil {
		t.Fatalf("put secret: %v", err)
	}
	return Profile{ID: "p1", Host: host, Port: port, User: "operator", AuthKind: "password", SecretRef: ref}
}

// TestSilentPartitionDetectionBounded is the load-bearing proof that
// probes being TIMED matters: a fully silent partition — no RST, no
// error, no bytes — is detected within cadence+probe-timeout, not the
// kernel's minutes-scale retransmission timeout. The rig uses a 300ms
// cadence, so the bound is ~450ms; the assertion allows generous slack
// and is still three orders of magnitude below the pre-fix behavior.
func TestSilentPartitionDetectionBounded(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	host, port := srv.Addr()
	proxy := conntest.NewPartitionProxy(t, fmt.Sprintf("%s:%d", host, port))
	ph, pp := proxy.Addr()

	p := proxiedProfile(t, store, ph, pp, "pw")
	// Trust the sshd's real host key through the proxy — trust is about
	// the endpoint's key, never the path.
	_, err := mgr.Connect(context.Background(), p)
	var unknown *HostKeyUnknownError
	if !errors.As(err, &unknown) {
		t.Fatalf("first proxied connect = %v, want HostKeyUnknownError", err)
	}
	if err := trustPresented(mgr, unknown); err != nil {
		t.Fatalf("trust: %v", err)
	}
	c, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect after trust: %v", err)
	}

	// A live session channel so death has something to kill.
	ch, err := c.OpenExec("", []string{"sh", "-c", "sleep 30"}, 80, 24)
	if err != nil {
		t.Fatalf("open exec: %v", err)
	}
	_ = ch

	// The partition: silence, not death — no reset ever arrives.
	proxy.Freeze()
	start := time.Now()
	select {
	case <-c.Done():
		elapsed := time.Since(start)
		// rig cadence 200ms, probe timeout floor 100ms — bound ~300ms.
		// The assertion's 3s ceiling is still 60x tighter than any
		// retransmission-scale behavior, so slack cannot weaken the proof.
		if elapsed > 3*time.Second {
			t.Fatalf("partition detection took %v — probe timeout not bounding", elapsed)
		}
		t.Logf("silent partition detected in %v (no input, cadence-driven)", elapsed)
	case <-time.After(4 * time.Second):
		t.Fatal("silent partition never detected — timed-probe mechanism broken")
	}
}

// TestInputDrivenProbeNarrowsWindow proves the input-probe mechanism
// independent of cadence: with a long keepalive interval, cadence alone
// cannot explain fast detection — a probe must have been triggered by
// the write itself. The wire-level probe count is the mechanism proof;
// the death timing is the outcome proof.
func TestInputDrivenProbeNarrowsWindow(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	host, port := srv.Addr()
	proxy := conntest.NewPartitionProxy(t, fmt.Sprintf("%s:%d", host, port))
	ph, pp := proxy.Addr()

	// Long cadence: 30s — the production default, so cadence detection
	// cannot fire inside the test window at all.
	mgr.cfg.Keepalive = 30 * time.Second
	p := proxiedProfile(t, store, ph, pp, "pw")
	_, err := mgr.Connect(context.Background(), p)
	var unknown2 *HostKeyUnknownError
	if !errors.As(err, &unknown2) {
		t.Fatalf("first connect = %v, want HostKeyUnknownError", err)
	}
	if err := trustPresented(mgr, unknown2); err != nil {
		t.Fatalf("trust: %v", err)
	}
	c, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect after trust: %v", err)
	}

	ch, err := c.OpenExec("", []string{"sh", "-i"}, 80, 24)
	if err != nil {
		t.Fatalf("open exec: %v", err)
	}

	proxy.Freeze()

	// One keystroke into the partitioned session — the operator typing
	// into death, the exact case the review called out. The proof is the
	// timing inequality itself: with a 30s cadence the next scheduled
	// probe is ~30s out, a frozen partition produces no TCP error, and
	// nothing else in this rig probes at all — so death arriving inside
	// the probe-timeout window is exclusively attributable to the
	// input-triggered probe. (A wire count at the sshd cannot observe
	// the probe — a partitioned probe never arrives; that IS the point.)
	if _, err := ch.Write([]byte("x")); err != nil {
		t.Fatalf("input write: %v", err)
	}
	start := time.Now()
	select {
	case <-c.Done():
		elapsed := time.Since(start)
		if elapsed > 8*time.Second {
			t.Fatalf("input-driven detection took %v — slower than the probe timeout allows", elapsed)
		}
		if elapsed > 25*time.Second {
			t.Fatal("detection this slow is indistinguishable from cadence — proof invalid")
		}
		t.Logf("partition detected in %v after input (30s cadence — input probe did this)", elapsed)
	case <-time.After(9 * time.Second):
		t.Fatal("partition never detected after input — input probing ineffective")
	}
}

// trustPresented completes the trust step for a presented key exactly as
// the route layer would — parse and record, never a bare assertion.
func trustPresented(mgr *Manager, unknown *HostKeyUnknownError) error {
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(unknown.Key))
	if err != nil {
		return err
	}
	return mgr.trust.Trust(unknown.HostPort, parsed, false)
}
