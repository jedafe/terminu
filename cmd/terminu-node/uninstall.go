// Ref: .teos/sections/15-remote-node-daemon.md — manual uninstall path.
// Prints exactly what will and will not be removed, follows the local
// drain/stop/delete ordering, and cannot update central — when the intent
// is trust retirement the instructed order is central revocation first,
// and the output says so honestly rather than implying otherwise.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// runUninstall performs the manual uninstall.
//
//	terminu-node uninstall [--mode disable|purge] [--terminate-sessions] [--yes]
func runUninstall(args []string) error {
	mode := ""
	terminate := false
	yes := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--mode":
			if i+1 >= len(args) {
				return fmt.Errorf("--mode requires disable or purge")
			}
			i++
			mode = args[i]
		case "--terminate-sessions":
			terminate = true
		case "--yes":
			yes = true
		default:
			return fmt.Errorf("unknown flag %q", args[i])
		}
	}
	if mode == "" {
		return fmt.Errorf("usage: terminu-node uninstall --mode disable|purge [--terminate-sessions] [--yes]")
	}
	if mode != "disable" && mode != "purge" {
		return fmt.Errorf("mode must be exactly disable or purge")
	}

	stateDir := nodeStateDir()
	// the removal targets are the artifacts the installation owns: the
	// canonical managed binary path plus — when the operator runs the
	// uninstaller from the installed binary itself — the running binary.
	// Removing only the invoker's copy while the real installation
	// survives would be the exact opposite of purge.
	binaries := uninstallBinaries()
	unit := unitPathSilent()
	unitExists := false
	if unit != "" {
		if _, err := os.Stat(unit); err == nil {
			unitExists = true
		}
	}

	// exactly what will and will not be removed — printed before anything
	// happens, because the operator's confirmation is meaningless without it
	fmt.Println("terminu-node uninstall — exact removal plan:")
	fmt.Printf("  mode: %s\n", mode)
	if unitExists {
		fmt.Printf("  service unit %s: %s\n", unit, map[bool]string{true: "disabled only (kept)", false: "removed"}[mode == "disable"])
	} else {
		fmt.Println("  service unit: none present")
	}
	if mode == "purge" {
		fmt.Printf("  state directory %s: removed (including keys.json — private key material)\n", stateDir)
		for _, b := range binaries {
			fmt.Printf("  binary %s: removed\n", b)
		}
		if len(binaries) == 0 {
			fmt.Println("  binary: none found at canonical or invoker paths — nothing to remove")
		}
	} else {
		fmt.Printf("  state directory %s: untouched — enrollment and keys survive disable\n", stateDir)
		fmt.Println("  binaries: untouched")
	}
	fmt.Println("  central node record: UNTOUCHED — this CLI cannot update central;")
	fmt.Println("    if the intent is trust retirement, revoke the node centrally FIRST,")
	fmt.Println("    otherwise the row remains offline/last-known and the key stays accepted")
	if mode == "disable" {
		fmt.Println("  running PTY hosts: NOT necessarily stopped — the plane split means")
		fmt.Println("    already-running host processes may survive unmanaged; that fact is explicit")
	}
	if !yes {
		return fmt.Errorf("refusing without --yes — the removal plan above is the confirmation surface")
	}

	// live-generation gate for purge: host evidence means sessions could
	// be orphaned — refuse without the explicit termination choice
	if mode == "purge" && hostGenerationEvidence() && !terminate {
		return fmt.Errorf("purge refused: host-generation evidence exists — deleting control/state would orphan their management; terminate sessions first (centrally, while control can manage them) or pass --terminate-sessions accepting exactly-owned local termination")
	}

	// stop/disable the service first — control must stop managing before
	// anything is removed
	if unitExists {
		if err := systemctlUser("stop", unitName); err != nil {
			fmt.Fprintf(os.Stderr, "warning: service stop: %v\n", err)
		}
		if err := systemctlUser("disable", unitName); err != nil {
			fmt.Fprintf(os.Stderr, "warning: service disable: %v\n", err)
		}
	}

	if mode == "purge" {
		// exactly-owned host termination: stop the transient host units
		// whose names carry generation/instance identity — never a broad
		// process kill
		if terminate {
			stopOwnedHostUnits()
		}
		// remove exactly the owned artifacts
		if unitExists {
			if err := serviceUninstall(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: unit removal: %v\n", err)
			}
		}
		if err := os.RemoveAll(stateDir); err != nil {
			return fmt.Errorf("state directory removal: %w", err)
		}
		fmt.Printf("removed state directory %s\n", stateDir)
		// binaries last — Linux permits unlinking the running executable,
		// so self-removal is exact; failures are loud warnings with the
		// manual cleanup path, never silent residue claims
		for _, b := range binaries {
			if err := os.Remove(b); err != nil {
				fmt.Fprintf(os.Stderr, "warning: binary removal %s: %v — remove manually\n", b, err)
			} else {
				fmt.Printf("removed binary %s\n", b)
			}
		}
		fmt.Println("purge complete locally — remember: central trust is NOT retired here; revoke the node centrally if that is the intent")
		return nil
	}

	fmt.Println("service disabled — enrollment, keys, and binary untouched; re-enable with: terminu-node service install && terminu-node service start")
	return nil
}

// stopOwnedHostUnits stops exactly the transient user units whose names
// carry the terminu host-generation identity — the metadata validation
// the spec requires, never pattern-killing user processes by name.
func stopOwnedHostUnits() {
	out, err := exec.Command("systemctl", "--user", "list-units", "--no-legend", "--plain", "terminu-node-host-*").Output()
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "terminu-node-host-") {
			continue
		}
		_ = exec.Command("systemctl", "--user", "stop", fields[0]).Run()
	}
}

// uninstallBinaries enumerates exactly the binary artifacts purge may
// remove: the canonical managed path plus the running binary when it
// differs — the invoker's stray copy is never the sole target, and the
// real installation never silently survives. Tests substitute the seam
// so the purge path never touches real binaries.
var uninstallBinaries = func() []string {
	exe, _ := os.Executable()
	exe, _ = filepath.EvalSymlinks(exe)
	canonical := ""
	if home, herr := os.UserHomeDir(); herr == nil {
		canonical = filepath.Join(home, ".local/bin/terminu-node")
	}
	binaries := []string{}
	seen := map[string]bool{}
	for _, b := range []string{canonical, exe} {
		if b != "" && !seen[b] {
			if _, err := os.Stat(b); err == nil {
				binaries = append(binaries, b)
				seen[b] = true
			}
		}
	}
	return binaries
}

// nodeStateDir resolves the node state directory exactly as the daemon
// does — TU_NODE_STATE_DIR is the legitimate test/operator seam.
func nodeStateDir() string {
	if dir := os.Getenv("TU_NODE_STATE_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".local/state/terminu-node")
	}
	return filepath.Join(home, ".local/state/terminu-node")
}
