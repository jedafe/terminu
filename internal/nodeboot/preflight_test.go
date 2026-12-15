package nodeboot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStagePreflightLingeringMissingRefusesByDefault(t *testing.T) {
	rig := newSSHRig(t)
	fakebin(t, "no") // systemd present, lingering disabled
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	err := o.stagePreflight(context.Background(), st, rig.conn, false)
	if err == nil {
		t.Fatal("missing lingering must fail by default — bootstrap never silently degrades persistence")
	}
	if !strings.Contains(err.Error(), "allow_session_bound") {
		t.Fatalf("failure must carry the override path honestly: %v", err)
	}
}

func TestStagePreflightLingeringMissingProceedsWithOverride(t *testing.T) {
	rig := newSSHRig(t)
	fakebin(t, "no")
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	if err := o.stagePreflight(context.Background(), st, rig.conn, true); err != nil {
		t.Fatalf("explicit session-bound override must proceed with degraded persistence: %v", err)
	}
}

func TestStagePreflightLingeringPresentClean(t *testing.T) {
	rig := newSSHRig(t)
	fakebin(t, "yes")
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	if err := o.stagePreflight(context.Background(), st, rig.conn, false); err != nil {
		t.Fatalf("persistent-capable endpoint must pass clean: %v", err)
	}
	// the writable directories genuinely exist in the scratch root —
	// preflight created them with real mkdir, not claims
	for _, dir := range []string{".local/bin", ".local/state/terminu-node"} {
		if _, err := statDir(rig.scratch, dir); err != nil {
			t.Fatalf("preflight must create %s: %v", dir, err)
		}
	}
}

// fakeSystemctlDegraded installs a systemctl in exactly the degraded
// shape real systems exhibit: is-system-running exits 1 (some user unit
// failed — common), while the manager itself is fully reachable —
// list-units exits 0. The pre-fix probe read is-system-running through
// capture, which discards stdout on nonzero exit, so degraded was
// indistinguishable from absent and bootstrap refused with a false
// "no systemd user manager" diagnosis.
func fakeSystemctlDegraded(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	systemctl := `#!/bin/sh
for a in "$@"; do
  case "$a" in
    is-system-running) echo degraded; exit 1 ;;
    list-units) exit 0 ;;
  esac
done
echo running
exit 0
`
	loginctl := "#!/bin/sh\necho yes\nexit 0\n"
	for name, body := range map[string]string{"systemctl": systemctl, "loginctl": loginctl} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	old := os.Getenv("PATH")
	t.Cleanup(func() { os.Setenv("PATH", old) })
	os.Setenv("PATH", dir+string(os.PathListSeparator)+old)
}

func TestStagePreflightDegradedManagerTolerated(t *testing.T) {
	rig := newSSHRig(t)
	fakeSystemctlDegraded(t)
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	if err := o.stagePreflight(context.Background(), st, rig.conn, false); err != nil {
		t.Fatalf("degraded-but-present manager must pass — presence is reachability, never health: %v", err)
	}
}

// absence must still refuse: systemd genuinely unreachable fails with
// the honest manual-enrollment path, never proceeds to fake a service.
func fakeSystemctlAbsent(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	systemctl := "#!/bin/sh\necho 'Failed to connect to bus: No medium found' >&2\nexit 1\n"
	loginctl := "#!/bin/sh\necho yes\nexit 0\n"
	for name, body := range map[string]string{"systemctl": systemctl, "loginctl": loginctl} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	old := os.Getenv("PATH")
	t.Cleanup(func() { os.Setenv("PATH", old) })
	os.Setenv("PATH", dir+string(os.PathListSeparator)+old)
}

func TestStagePreflightAbsentManagerRefuses(t *testing.T) {
	rig := newSSHRig(t)
	fakeSystemctlAbsent(t)
	o := testOrchestrator(t)
	st := &opState{remoteUser: "root"}
	err := o.stagePreflight(context.Background(), st, rig.conn, true)
	if err == nil {
		t.Fatal("absent systemd user manager must refuse even with the session-bound override — no persistent service exists at all")
	}
	if !strings.Contains(err.Error(), "systemd") {
		t.Fatalf("refusal must name the missing subsystem honestly: %v", err)
	}
}
