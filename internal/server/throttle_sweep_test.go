package server

import (
	"strconv"
	"testing"
	"time"
)

// Ref: .teos/sections/10-api-ws-contracts.md — credential-throttle memory
// honesty. The throttle's pruning happens inside the per-key check, so a
// key never retried keeps its stale entries forever: spraying failed
// logins with distinct usernames grows the map without bound even though
// every entry is long dead. Memory honesty demands the residue die with
// the window that made it meaningless.
func TestLoginThrottleSweepsDeadKeys(t *testing.T) {
	th := loginThrottle{fails: map[string][]time.Time{}}
	// the attack residue shape: many distinct keys, every entry aged past
	// the window — dead weight that pre-fix never leaves memory
	dead := time.Now().Add(-throttleWindow - time.Minute)
	for i := 0; i < 512; i++ {
		th.fails["u:dead-key-"+strconv.Itoa(i)] = []time.Time{dead}
	}
	// live keys must survive any sweep — the throttle's actual purpose
	live := time.Now()
	th.fails["u:live-key"] = []time.Time{live}

	// ordinary throttle traffic — the sweep must ride on it, not on a
	// janitor the deployment has to run
	_ = th.limited("u:innocent")
	th.fail("u:innocent")

	for k := range th.fails {
		if len(k) > 10 && k[:10] == "u:dead-key" {
			t.Fatalf("dead key %q survived — throttle memory grows without bound", k)
		}
	}
	if _, ok := th.fails["u:live-key"]; !ok {
		t.Fatal("live key swept — the throttle forgot an active attacker")
	}
}

// TestLoginThrottleFailAppendRespectsWindow — the per-key discipline
// itself must survive the sweep design: five failures inside the window
// still throttle the sixth.
func TestLoginThrottleFailAppendRespectsWindow(t *testing.T) {
	th := loginThrottle{fails: map[string][]time.Time{}}
	for i := 0; i < throttleMax; i++ {
		if th.limited("u:victim") {
			t.Fatalf("limited at %d pre-fail — phantom throttle", i)
		}
		th.fail("u:victim")
	}
	if !th.limited("u:victim") {
		t.Fatal("not limited after throttleMax failures — the throttle is decorative")
	}
}
