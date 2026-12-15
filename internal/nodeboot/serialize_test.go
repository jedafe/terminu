package nodeboot

import (
	"context"
	"errors"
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
