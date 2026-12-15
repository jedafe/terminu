// Ref: .teos/sections/15-remote-node-daemon.md — install/lifetime mode.
// Central displays the mode as node health rather than pretending
// equivalent persistence: systemd with lingering is persistent, systemd
// without lingering is session-bound degraded, anything else is manual
// foreground/operator-supervised and non-persistent.
package nctrl

import (
	"os"
	"os/exec"
	"strings"
)

// Install mode vocabulary — registered in the websocket catalog.
const (
	InstallSystemdPersistent   = "systemd_persistent"
	InstallSystemdSessionBound = "systemd_session_bound"
	InstallManual              = "manual"
)

// detectInstallMode reports the persistence truth of this control
// process. INVOCATION_ID is set by systemd for every service/transient
// unit it launches — its presence means the user manager owns this
// process's lifetime, and lingering is what decides whether that
// lifetime survives logout.
func detectInstallMode() string {
	if os.Getenv("INVOCATION_ID") == "" {
		return InstallManual
	}
	if lingerEnabled() {
		return InstallSystemdPersistent
	}
	return InstallSystemdSessionBound
}

func lingerEnabled() bool {
	user := os.Getenv("USER")
	if user == "" {
		return false
	}
	out, err := exec.Command("loginctl", "show-user", user, "--property=Linger", "--value").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "yes"
}
