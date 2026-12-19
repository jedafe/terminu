// Ref: .teos/sections/15-remote-node-daemon.md — manual upgrade path.
// The same local digest/install/restart ordering as assisted upgrade:
// verification is mandatory before anything, install is atomic, and the
// restart is exactly the owned systemd unit when managed — foreground
// installs report restart-required honestly rather than replacing their
// own running process or guessing the supervisor. Central health is
// never claimable here — only the next authenticated channel proves it.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// currentBinaryPath is a test seam. Production must measure the running
// binary itself; inside `go test` os.Args[0] is the generated test harness,
// which would run the test suite recursively rather than the package's
// build-facts verb.
var currentBinaryPath = func() string { return os.Args[0] }

// runUpgrade performs the manual upgrade: verify, gate, install, restart.
//
//	terminu-node upgrade <artifact-file> [--digest sha256] [--allow-unmanaged-incompatible]
func runUpgrade(args []string) error {
	var file, digest string
	var allowIncompatible bool
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--digest":
			if i+1 >= len(args) {
				return fmt.Errorf("--digest requires a hex sha256 value")
			}
			i++
			digest = args[i]
		case "--allow-unmanaged-incompatible":
			allowIncompatible = true
		default:
			if file != "" {
				return fmt.Errorf("exactly one artifact file argument")
			}
			file = args[i]
		}
	}
	if file == "" {
		return fmt.Errorf("usage: terminu-node upgrade <artifact-file> [--digest sha256] [--allow-unmanaged-incompatible]")
	}
	body, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("artifact read: %w", err)
	}
	// digest verification is mandatory — explicit flag or the companion
	// sidecar; an unverifiable artifact is never installed
	if digest == "" {
		sidecar, err := os.ReadFile(file + ".sha256")
		if err != nil {
			return fmt.Errorf("no digest given and no companion .sha256 sidecar — verification is mandatory, upgrade refuses")
		}
		fields := strings.Fields(string(sidecar))
		if len(fields) == 0 {
			return fmt.Errorf("companion sidecar malformed")
		}
		digest = fields[0]
	}
	sum := sha256.Sum256(body)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(digest)) {
		return fmt.Errorf("artifact digest mismatch — refusing to install unverified bytes")
	}

	// protocol compatibility: the candidate binary reports its own facts
	// — a breaking host-protocol change refuses while host generations
	// exist, unless the operator explicitly accepted unmanaged survival
	facts, err := probeBuildFacts(file)
	if err != nil {
		// the common case is a downloaded artifact without its execute
		// bit — diagnose that exactly instead of misreporting corruption
		if fi, serr := os.Stat(file); serr == nil && fi.Mode()&0o111 == 0 {
			return fmt.Errorf("artifact %s is not executable — chmod +x it first (downloaders often strip the bit); refusing to guess whether it is a terminu-node binary", file)
		}
		return fmt.Errorf("artifact cannot report build facts — not a terminu-node binary: %w", err)
	}
	current, err := probeBuildFacts(currentBinaryPath())
	if err == nil {
		breaking := facts.HostProtocol.Max < current.HostProtocol.Min || facts.HostProtocol.Min > current.HostProtocol.Max
		if breaking && hostGenerationEvidence() && !allowIncompatible {
			return fmt.Errorf("breaking host-protocol change (current %d-%d, candidate %d-%d) with existing host generations — old PTYs would survive unmanaged and rollback would be required to manage them again; pass --allow-unmanaged-incompatible only with that consequence accepted",
				current.HostProtocol.Min, current.HostProtocol.Max, facts.HostProtocol.Min, facts.HostProtocol.Max)
		}
	}

	// install: write temp in the target directory, verify the written
	// bytes again, atomically rename — never a partial binary
	target, err := upgradeTarget()
	if err != nil {
		return err
	}
	tmp := target + ".upgrade-tmp"
	if err := os.WriteFile(tmp, body, 0755); err != nil {
		return fmt.Errorf("temporary install write: %w", err)
	}
	verify, err := os.ReadFile(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	vsum := sha256.Sum256(verify)
	if !strings.EqualFold(hex.EncodeToString(vsum[:]), digest) {
		os.Remove(tmp)
		return fmt.Errorf("written-bytes verification failed — install aborted before rename")
	}
	if err := os.Rename(tmp, target); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("atomic install rename: %w", err)
	}
	fmt.Printf("installed verified upgrade (sha256 %s) at %s\n", digest[:16], target)

	// restart ordering: the owned systemd unit when managed, honest
	// restart-required otherwise — never self-replacement gymnastics
	if _, err := os.Stat(unitPathSilent()); err == nil {
		if err := systemctlUser("restart", unitName); err != nil {
			return fmt.Errorf("installed but the controlled restart failed — restart manually: %w", err)
		}
		fmt.Println("controlled restart issued — central health is proven only by the next authenticated channel, never by this install")
		return nil
	}
	fmt.Println("restart-required: foreground/operator-supervised install — restart the daemon yourself; central health is proven only by the next authenticated channel")
	return nil
}

// buildFactsShape is the probe output the build-facts verb emits.
type buildFactsShape struct {
	HostProtocol struct {
		Min int `json:"min"`
		Max int `json:"max"`
	} `json:"host_protocol"`
}

// probeBuildFacts runs the binary's build-facts verb — structured argv,
// never shell.
func probeBuildFacts(bin string) (*buildFactsShape, error) {
	out, err := exec.Command(bin, "build-facts").Output()
	if err != nil {
		return nil, err
	}
	var facts buildFactsShape
	if err := json.Unmarshal(out, &facts); err != nil {
		return nil, err
	}
	return &facts, nil
}

// hostGenerationEvidence reports whether any live host generation exists
// on this machine — the condition under which a breaking upgrade or a
// purge orphans session management. The evidence is live processes, not
// filesystem residue: hosts run as systemd transient units in managed
// installs and as detached children otherwise, and the rendezvous is an
// abstract socket that leaves no file. Undeterminable evidence resolves
// to the safest assumption — generations exist.
func hostGenerationEvidence() bool {
	// managed installs: live transient host units are exact proof
	if out, err := exec.Command("systemctl", "--user", "list-units", "--no-legend", "--plain", "terminu-node-host-*").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) > 0 && strings.HasPrefix(fields[0], "terminu-node-host-") {
				return true
			}
		}
	}
	// universal truth, covering foreground and orphaned hosts: a live
	// host process is the node binary running `pty-host` — argv shape is
	// exactly `exe pty-host <generation> <instance> <rendezvous>`
	return hostProcessesRunning()
}

// procRoot is the scan root — a seam so tests can plant deterministic
// process evidence instead of depending on the real machine's processes.
var procRoot = "/proc"

// hostProcessesRunning scans the process table for same-uid processes
// whose argv is a terminu-node host. Scan failure is undeterminable
// evidence — the safest answer is that generations exist.
func hostProcessesRunning() bool {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return true
	}
	self := os.Getuid()
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		cmdline, err := os.ReadFile(procRoot + "/" + e.Name() + "/cmdline")
		if err != nil {
			continue // kernel thread, or the process exited mid-scan
		}
		parts := bytes.Split(bytes.TrimRight(cmdline, "\x00"), []byte{0})
		if len(parts) < 2 {
			continue
		}
		if string(parts[1]) != "pty-host" {
			continue
		}
		if !strings.Contains(string(parts[0]), "terminu-node") {
			continue
		}
		fi, err := os.Stat(procRoot + "/" + e.Name())
		if err != nil {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		if int(st.Uid) == self {
			return true
		}
	}
	return false
}

// unitPathSilent resolves the unit path without erroring when absent.
func unitPathSilent() string {
	p, err := unitPath()
	if err != nil {
		return ""
	}
	return p
}

// upgradeTarget resolves the binary this process runs from — the install
// target. Tests substitute a scratch path so the rename never touches the
// real test binary.
var upgradeTarget = func() (string, error) {
	target, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("install target resolution: %w", err)
	}
	target, err = filepath.EvalSymlinks(target)
	if err != nil {
		return "", fmt.Errorf("install target resolution: %w", err)
	}
	return target, nil
}
