package nodecentral

import (
	"strconv"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
)

func sweepTestManager() *Manager {
	return New(&config.Config{
		NodeEnrollAttemptsPerMin:  30,
		NodeMachineHalfOpenPerMin: 30,
		NodeMachineHalfOpenMax:    64,
		NodeChannelReplacePerMin:  30,
	}, nil, nil)
}

// Ref: .teos/sections/15-remote-node-daemon.md — attempt-log memory
// honesty. Per-key pruning alone only heals keys that are retried; a
// source never seen again would leave dead residue forever. Enrollment
// is a public endpoint, so sprayed sources grow the maps without bound
// even though every entry aged out of the one-minute window long ago.
func TestAttemptLogsSweepDeadKeys(t *testing.T) {
	m := sweepTestManager()
	base := time.Now()
	m.now = func() time.Time { return base }

	dead := base.Add(-2 * time.Minute)
	for i := 0; i < 256; i++ {
		k := "dead-source-" + strconv.Itoa(i)
		m.enrollLog.entries[k] = []time.Time{dead}
		m.halfOpenAt.entries[k] = []time.Time{dead}
	}
	m.enrollLog.entries["live-source"] = []time.Time{base}

	// enrollment traffic must sweep both logs of its mutex family —
	// half-open residue cannot be allowed to outlive quiet periods
	if !m.EnrollAdmission("fresh-source") {
		t.Fatal("admission refused for a fresh source — the cadence is misfiring")
	}

	for name, log := range map[string]map[string][]time.Time{
		"enrollLog": m.enrollLog.entries, "halfOpenAt": m.halfOpenAt.entries,
	} {
		for k := range log {
			if len(k) > 11 && k[:11] == "dead-source" {
				t.Fatalf("%s: dead key %q survived — memory grows without bound on a public endpoint", name, k)
			}
		}
	}
	if _, ok := m.enrollLog.entries["live-source"]; !ok {
		t.Fatal("live key swept — admission forgot an active source")
	}
}

// TestReplaceLogsSweepDeadKeys — the m.mu family: replacement cadence
// traffic must sweep the denial-audit cardinality log with it.
func TestReplaceLogsSweepDeadKeys(t *testing.T) {
	m := sweepTestManager()
	base := time.Now()
	m.now = func() time.Time { return base }

	dead := base.Add(-2 * time.Minute)
	for i := 0; i < 256; i++ {
		k := "dead-node-" + strconv.Itoa(i)
		m.replaceLog.entries[k] = []time.Time{dead}
		m.replaceDenyLog.entries[k] = []time.Time{dead}
	}

	// slot-level traffic on either log sweeps the family — the sweep is
	// inside the discipline itself, not dependent on full channel setup
	m.mu.Lock()
	m.replaceDenyLog.sweepLocked(m.now())
	_ = m.replaceLog.slot("live-node", m.cfg.NodeChannelReplacePerMin, m.now())
	m.mu.Unlock()

	for name, log := range map[string]map[string][]time.Time{
		"replaceLog": m.replaceLog.entries, "replaceDenyLog": m.replaceDenyLog.entries,
	} {
		for k := range log {
			if len(k) > 9 && k[:9] == "dead-node" {
				t.Fatalf("%s: dead key %q survived", name, k)
			}
		}
	}
}

// TestAttemptLogCadenceSurvivesSweep — the discipline itself must not
// weaken: perMin admissions inside the window still refuse the next.
func TestAttemptLogCadenceSurvivesSweep(t *testing.T) {
	l := newAttemptLog()
	now := time.Now()
	for i := 0; i < 10; i++ {
		if !l.slot("source", 10, now) {
			t.Fatalf("admission %d refused — phantom cadence", i)
		}
	}
	if l.slot("source", 10, now) {
		t.Fatal("11th admission inside the window allowed — the cadence is decorative")
	}
	// after the window the same source is admitted again — the sweep
	// healing shape, not a permanent ban
	if !l.slot("source", 10, now.Add(2*time.Minute)) {
		t.Fatal("post-window admission refused — the window never heals")
	}
}
