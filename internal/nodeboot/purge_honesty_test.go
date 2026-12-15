package nodeboot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSystemctlScriptable installs a systemctl whose behavior the test
// controls through files in a state dir: `units` lists host units, and
// the marker files fail_enum/fail_stop force the failure paths. The real
// shell resolution executes it — output-shape truth, no system mutation.
func fakeSystemctlScriptable(t *testing.T) (stateDir string) {
	t.Helper()
	dir := t.TempDir()
	state := t.TempDir()
	script := `#!/bin/sh
state="` + state + `"
cmd=""
for a in "$@"; do
  case "$a" in
    list-units|stop|disable|daemon-reload) [ -z "$cmd" ] && cmd="$a" ;;
  esac
done
case "$cmd" in
  list-units)
    if [ -f "$state/fail_enum" ]; then echo "enumeration broken" >&2; exit 1; fi
    if [ -f "$state/units" ]; then cat "$state/units"; fi
    exit 0 ;;
  stop)
    if [ -f "$state/fail_stop" ]; then echo "stop broken" >&2; exit 1; fi
    unit=""
    for a in "$@"; do case "$a" in terminu-node-host-*) unit="$a";; esac; done
    if [ -n "$unit" ] && [ -f "$state/units" ]; then
      grep -v "^$unit" "$state/units" > "$state/units.tmp" 2>/dev/null || true
      mv "$state/units.tmp" "$state/units"
    fi
    exit 0 ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	old := os.Getenv("PATH")
	t.Cleanup(func() { os.Setenv("PATH", old) })
	os.Setenv("PATH", dir+string(os.PathListSeparator)+old)
	return state
}

func purgeRigWithUnit(t *testing.T, state, unitSpec string) (*sshRig, *Orchestrator, *opState) {
	t.Helper()
	rig := newSSHRig(t)
	fakeTerminuNode(t, rig.scratch, "node_id=n_x")
	// the state directory must exist in every scenario — its survival or
	// deletion is the proof evidence these tests assert on
	sd := filepath.Join(rig.scratch, ".local/state/terminu-node")
	if err := os.MkdirAll(sd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sd, "keys.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	o := testOrchestrator(t)
	opID := newOpID()
	st := &opState{opID: opID, nodeID: "n_x"}
	if unitSpec != "" {
		if err := os.WriteFile(filepath.Join(state, "units"), []byte(unitSpec), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return rig, o, st
}

// Enumeration failure is fatal — purge must never delete what it cannot
// prove orphan-free, and the refusal names the manual path honestly.
func TestPurgeEnumerationFailureRefuses(t *testing.T) {
	state := fakeSystemctlScriptable(t)
	rig, o, st := purgeRigWithUnit(t, state, "")
	if err := os.WriteFile(filepath.Join(state, "fail_enum"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	err := o.stagePurge(context.Background(), st, rig.conn)
	if err == nil {
		t.Fatal("enumeration failure must fail purge — blind deletion is never acceptable")
	}
	if !strings.Contains(err.Error(), "cannot prove") {
		t.Fatalf("refusal must state the proof obligation: %v", err)
	}
	// the state directory must SURVIVE — nothing deletes before proof
	if _, err := os.Stat(filepath.Join(rig.scratch, ".local/state/terminu-node")); err != nil {
		t.Fatal("state directory must survive a refused purge")
	}
}

// A surviving host unit after stopping is terminal proof of orphaned
// session management — deletion must refuse and residue must survive.
func TestPurgeSurvivingUnitRefuses(t *testing.T) {
	state := fakeSystemctlScriptable(t)
	rig, o, st := purgeRigWithUnit(t, state, "terminu-node-host-g1-i1.service loaded active running\n")
	// stop never removes the unit — the stop binary ignores it via fail_stop
	if err := os.WriteFile(filepath.Join(state, "fail_stop"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	err := o.stagePurge(context.Background(), st, rig.conn)
	if err == nil {
		t.Fatal("surviving host units must fail purge — orphaned sessions are the exact disaster this ordering prevents")
	}
	if !strings.Contains(err.Error(), "terminu-node-host-g1-i1") {
		t.Fatalf("refusal must name the surviving units as evidence: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rig.scratch, ".local/state/terminu-node")); err != nil {
		t.Fatal("state must survive refused purge — retry remains possible")
	}
}

// The honest happy path: owned units are stopped, verified absent, and
// the evidence is durable — deletion then proceeds.
func TestPurgeStopsAndVerifiesOwnedUnits(t *testing.T) {
	state := fakeSystemctlScriptable(t)
	rig, o, st := purgeRigWithUnit(t, state, "terminu-node-host-g1-i1.service loaded active running\n")
	sd := filepath.Join(rig.scratch, ".local/state/terminu-node")
	if err := o.stagePurge(context.Background(), st, rig.conn); err != nil {
		t.Fatalf("honest purge path: %v", err)
	}
	// the unit file in the fake's state must be empty — stop ran
	units, _ := os.ReadFile(filepath.Join(state, "units"))
	if strings.Contains(string(units), "terminu-node-host") {
		t.Fatalf("owned unit must have been stopped: %q", units)
	}
	// deletion evidence: state dir gone, foreign files untouched
	if _, err := os.Stat(sd); !os.IsNotExist(err) {
		t.Fatal("state directory must be removed in a successful purge")
	}
}
