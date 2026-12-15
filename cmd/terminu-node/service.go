// Ref: .teos/sections/15-remote-node-daemon.md — service management.
// The systemd-user unit is the supported persistent installation; the
// unit text is spec-fixed, KillMode=process is load-bearing (control
// restart must not sweep PTY hosts into its cgroup), and non-default
// state directories propagate with correct systemd escaping because a
// unit reading a different binding is worse than refusing.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jedafe/terminu/internal/node/nodecfg"
)

const (
	unitName = "terminu-node.service"
	// managedBinary is the spec-fixed managed install scope — operators
	// deliberately installing elsewhere own service-path differences
	// manually and write their own unit.
	managedBinary = ".local/bin/terminu-node"
)

// unitText renders the spec-fixed unit. A non-default effective state
// directory propagates through Environment= with correct systemd
// escaping: a unit silently reading a different binding is worse than
// refusing, so escaping failure is an error, never a fallback.
func unitText(stateDir, defaultDir string) (string, error) {
	unit := `[Unit]
Description=Terminu node control

[Service]
Type=simple
ExecStart=%h/.local/bin/terminu-node run
Restart=always
RestartSec=2s
KillMode=process
`
	if stateDir != defaultDir {
		esc, err := systemdEnvEscape(stateDir)
		if err != nil {
			return "", err
		}
		unit += "Environment=TU_NODE_STATE_DIR=" + esc + "\n"
	}
	unit += `
[Install]
WantedBy=default.target
`
	return unit, nil
}

// systemdEnvEscape quotes one environment value for unit syntax: systemd
// honors double-quoted strings with backslash escapes; a value that
// cannot round-trip (embedded newline) is a refusal, never silent mangling.
func systemdEnvEscape(v string) (string, error) {
	if strings.ContainsAny(v, "\n\r") {
		return "", fmt.Errorf("state directory contains a newline and cannot be encoded into a systemd unit")
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range v {
		switch r {
		case '\\', '"':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String(), nil
}

func unitPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "systemd", "user", unitName), nil
}

// runService implements install/start/stop/status/uninstall for the
// owned systemd user unit — nothing else is ever manipulated.
func runService(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: terminu-node service install|start|stop|status|uninstall")
	}
	switch args[0] {
	case "install":
		return serviceInstall()
	case "start":
		return systemctlUser("start", unitName)
	case "stop":
		return systemctlUser("stop", unitName)
	case "status":
		return systemctlUser("status", unitName)
	case "uninstall":
		return serviceUninstall()
	default:
		return fmt.Errorf("unknown service verb %q", args[0])
	}
}

// systemctlUser runs exactly one user-manager verb against the owned
// unit — the failure text is passed through because systemctl's own
// diagnostics are the actionable truth.
func systemctlUser(verb, unit string) error {
	cmd := exec.Command("systemctl", "--user", verb, unit)
	out, err := cmd.CombinedOutput()
	if len(out) > 0 {
		fmt.Print(string(out))
	}
	if err != nil {
		return fmt.Errorf("systemctl --user %s %s failed: %w", verb, unit, err)
	}
	return nil
}

// userManagerAvailable probes the user bus — in containers or minimal
// sessions there is no user manager and persistent installation is
// honestly impossible here. is-system-running exits nonzero for most
// states, so the state string on stdout — not the exit code — is the
// evidence the bus answered.
func userManagerAvailable() bool {
	cmd := exec.Command("systemctl", "--user", "is-system-running")
	out, _ := cmd.Output()
	switch strings.TrimSpace(string(out)) {
	case "running", "degraded", "starting", "initializing", "maintenance", "stopping", "exiting":
		return true
	}
	return false
}

// systemctlUserBare runs unitless user-manager verbs like daemon-reload.
func systemctlUserBare(verb string) error {
	cmd := exec.Command("systemctl", "--user", verb)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl --user %s failed: %v — %s", verb, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func serviceInstall() error {
	cfg, err := nodecfg.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	managed := filepath.Join(home, managedBinary)
	st, err := os.Stat(managed)
	if err != nil || st.IsDir() {
		return fmt.Errorf("managed binary %s not found — install the verified terminu-node binary there first (the managed install scope is spec-fixed; operators installing elsewhere write their own unit)", managed)
	}
	if st.Mode()&0111 == 0 {
		return fmt.Errorf("managed binary %s is not executable", managed)
	}
	if !userManagerAvailable() {
		return fmt.Errorf("no systemd user manager available — persistent installation impossible here; foreground `terminu-node run` is valid but non-persistent")
	}

	unit, err := unitText(cfg.StateDir, nodecfg.Defaults().StateDir)
	if err != nil {
		return err
	}
	path, err := unitPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(unit), 0644); err != nil {
		return fmt.Errorf("unit write: %w", err)
	}
	if err := systemctlUserBare("daemon-reload"); err != nil {
		return err
	}
	if err := systemctlUser("enable", unitName); err != nil {
		return err
	}

	// lingering decides whether the user manager — and therefore control —
	// survives logout. One noninteractive self-service attempt, never
	// sudo, never a hidden authentication prompt.
	linger := lingerEnabled()
	if !linger {
		cmd := exec.Command("loginctl", "--no-ask-password", "enable-linger")
		_ = cmd.Run() // best-effort single attempt; the re-check is truth
		linger = lingerEnabled()
	}
	if linger {
		fmt.Println("service installed and enabled — persistent (lingering enabled)")
	} else {
		fmt.Println("service installed and enabled — session-bound degraded: the user manager can stop shortly after logout, taking control and possibly host services with it")
	}
	fmt.Println("start with: terminu-node service start")
	return nil
}

func lingerEnabled() bool {
	user := os.Getenv("USER")
	if user == "" {
		return false
	}
	cmd := exec.Command("loginctl", "show-user", user, "--property=Linger", "--value")
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "yes"
}

func serviceUninstall() error {
	// manipulate only the owned unit — never the binary, state, or any
	// other file; the semantic uninstall path is `terminu-node uninstall`.
	if err := systemctlUser("disable", unitName); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return err
		}
		// already-disabled/not-found still proceeds to unit removal —
		// uninstall is idempotent cleanup of exactly the owned unit
	}
	path, err := unitPath()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unit removal: %w", err)
	}
	_ = systemctlUserBare("daemon-reload")
	fmt.Println("service unit removed — binary, state, and enrollment untouched")
	return nil
}
