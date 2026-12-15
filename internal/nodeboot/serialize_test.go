package nodeboot

import (
	"context"
	"errors"
	"github.com/jedafe/terminu/internal/conn"
	"sync"
	"testing"
)

// The serialization contract: concurrent claims for one endpoint yield
// exactly one winner — check-and-claim is a single critical section,
// never the check-then-act race the original ordering allowed.
func TestClaimEndpointConcurrentExactOneWinner(t *testing.T) {
	o := testOrchestrator(t)
	const racers = 32
	var wg sync.WaitGroup
	wins := make(chan bool, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wins <- o.claimEndpoint("host:22:user", "op-x")
		}()
	}
	wg.Wait()
	close(wins)
	count := 0
	for w := range wins {
		if w {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("exactly one claim may win — got %d of %d", count, racers)
	}
	// a post-completion release lets the next operation in — serialization
	// is per-operation, not a permanent lockout
	o.releaseEndpoint("host:22:user")
	if !o.claimEndpoint("host:22:user", "op-y") {
		t.Fatal("released endpoint must accept the next claim")
	}
}

// The integration half: concurrent validation entry points for the same
// endpoint never both commit — exactly one reaches the operation row.
func TestConcurrentBootstrapExactlyOneCommits(t *testing.T) {
	rig := newBootRig(t, true)
	pid := rig.seedProfile(t)
	const racers = 8
	var wg sync.WaitGroup
	errs := make([]error, racers)
	ids := make([]string, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			id, err := rig.o.Bootstrap(context.Background(), BootstrapRequest{
				SSHProfileID: pid, ArtifactVersion: "v9.9.9",
			})
			errs[n] = err
			ids[n] = id
		}(i)
	}
	wg.Wait()
	succeeded := 0
	conflicted := 0
	for i, err := range errs {
		if err == nil && ids[i] != "" {
			succeeded++
			continue
		}
		if errors.Is(err, ErrEndpointBusy) {
			conflicted++
		}
	}
	if succeeded != 1 {
		t.Fatalf("exactly one bootstrap may commit — got %d (conflicts %d, errs %v)", succeeded, conflicted, errs)
	}
	if conflicted == 0 {
		t.Fatalf("test not discriminating — expected some racers to hit the typed conflict, got errs %v", errs)
	}
	// every loser is either the typed serialization conflict or lost the
	// enrollment-mint race downstream — never a second committed operation
	for i, err := range errs {
		if err == nil {
			continue
		}
		if !errors.Is(err, ErrEndpointBusy) {
			t.Logf("racer %d non-conflict error (acceptable if pre-commit validation): %v", i, err)
		}
	}
}

// The spelling-bypass closure: one machine reached as 127.0.0.1 and as
// localhost is ONE serialization unit — the verified host-key identity
// is the machine, not the spelled endpoint. Pre-fix this test failed:
// spelling-keyed serialization let both operations commit.
func TestSerializationMachineIdentityAcrossSpellings(t *testing.T) {
	rig := newBootRig(t, true)
	// trust the SAME machine under its second spelling — exactly what an
	// operator does when both name and address are in use
	if err := rig.trust.Trust(conn.NormalizeHostPort("localhost", rig.port), rig.srv.HostKey(), false); err != nil {
		t.Fatal(err)
	}
	ref, err := rig.secrets.Put([]byte("bootpass"))
	if err != nil {
		t.Fatal(err)
	}
	// profile A — the address spelling (matches the rig's seeded trust)
	paramsA := genCreateProfile(rig.host, rig.port)
	paramsA.SecretRef = sqlNullString(ref)
	rowA, err := rig.q.CreateSSHProfile(context.Background(), paramsA)
	if err != nil {
		t.Fatal(err)
	}
	// profile B — the name spelling, same machine, same user
	paramsB := genCreateProfile("localhost", rig.port)
	paramsB.Name = "test-name-spelling"
	paramsB.SecretRef = sqlNullString(ref)
	rowB, err := rig.q.CreateSSHProfile(context.Background(), paramsB)
	if err != nil {
		t.Fatal(err)
	}
	// first operation commits against spelling A
	opA, err := rig.o.Bootstrap(context.Background(), BootstrapRequest{
		SSHProfileID: rowA.ID, ArtifactVersion: "v9.9.9",
	})
	if err != nil {
		t.Fatalf("first bootstrap: %v", err)
	}
	if opA == "" {
		t.Fatal("op id missing")
	}
	// the same machine spelled as localhost must conflict — it is the
	// same serialization unit regardless of endpoint spelling
	_, err = rig.o.Bootstrap(context.Background(), BootstrapRequest{
		SSHProfileID: rowB.ID, ArtifactVersion: "v9.9.9",
	})
	if !errors.Is(err, ErrEndpointBusy) {
		t.Fatalf("same machine spelled differently must conflict — got %v (the spelling bypass is open)", err)
	}
	// control: a genuinely different machine must NOT be blocked — the
	// fingerprint key never false-positive serializes. Simulate by
	// checking the key composition directly: same user, different fp.
	if machineKey("fp-a", "root") == machineKey("fp-b", "root") {
		t.Fatal("distinct machine identities must never collide")
	}
	if machineKey("fp-a", "root") == machineKey("fp-a", "deploy") {
		t.Fatal("per-user installations on one machine are independent targets")
	}
}
