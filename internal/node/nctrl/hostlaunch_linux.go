// Ref: .teos/sections/15-remote-node-daemon.md — PTY-host launching.
// Under a systemd user manager hosts launch as independent transient
// user services so the user manager — not node-control — is their
// parent; elsewhere control falls back to the detached direct exec.
package nctrl

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// systemdUserAvailable probes the user manager once per control
// lifetime — the state string on stdout, not the exit code, is the
// evidence the bus answered (is-system-running exits nonzero for most
// states).
func systemdUserAvailable() bool {
	out, _ := exec.Command("systemctl", "--user", "is-system-running").Output()
	switch strings.TrimSpace(string(out)) {
	case "running", "degraded", "starting", "initializing", "maintenance", "stopping", "exiting":
		return true
	}
	return false
}

// hostEnvPropagation computes the exact TU_NODE_* set the transient
// host service must inherit: systemd does not implicitly give the
// transient service node-control's process environment, and a host
// reading a different state root or different resource/protocol caps
// enforces a configuration the operator never chose. The effective
// state directory is always set explicitly — it may be the catalogued
// default rather than an inherited env var. Values are nonsecret
// numeric/path policy only; key material never appears here.
func hostEnvPropagation(stateDir string) []string {
	seen := map[string]bool{"TU_NODE_STATE_DIR": true}
	out := []string{"TU_NODE_STATE_DIR=" + stateDir}
	for _, env := range os.Environ() {
		if !strings.HasPrefix(env, "TU_NODE_") {
			continue
		}
		name, _, _ := strings.Cut(env, "=")
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, env)
	}
	return out
}

// launchHostSystemd starts the host generation as an independent
// transient user service: Restart=no because a dead host cannot honestly
// resume its PTYs, --collect so a finished generation leaves no unit
// residue, no ordering relationship to the control unit. The launch is
// structured argv end-to-end.
func launchHostSystemd(ctx context.Context, exe, generation, instance, rendezvous, stateDir string) error {
	unit := "terminu-node-host-" + generation + "-" + instance
	args := []string{
		"--user", "--no-block", "--collect",
		"--unit", unit,
		"--property", "Restart=no",
	}
	for _, env := range hostEnvPropagation(stateDir) {
		args = append(args, "--setenv", env)
	}
	args = append(args, "--", exe, "pty-host", generation, instance, rendezvous)
	cmd := exec.CommandContext(ctx, "systemd-run", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("systemd-run host launch: %v — %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
