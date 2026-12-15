// Ref: .teos/sections/15-remote-node-daemon.md — manual upgrade path.
// The same local digest/install/restart ordering as assisted upgrade:
// verification is mandatory before anything, install is atomic, and the
// restart is exactly the owned systemd unit when managed — foreground
// installs report restart-required honestly rather than replacing their
// own running process or guessing the supervisor. Central health is
// never claimable here — only the next authenticated channel proves it.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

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
		return fmt.Errorf("artifact cannot report build facts — not a terminu-node binary: %w", err)
	}
	current, err := probeBuildFacts(os.Args[0])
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

// hostGenerationEvidence reports whether any host-generation trace exists
// in the state directory — journal or rendezvous residue is proof the
// machine has run sessions whose management would be lost.
func hostGenerationEvidence() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return true // unknown — safest assumption is generations exist
	}
	stateDir := os.Getenv("TU_NODE_STATE_DIR")
	if stateDir == "" {
		stateDir = filepath.Join(home, ".local/state/terminu-node")
	}
	matches, _ := filepath.Glob(filepath.Join(stateDir, "host-*.log*"))
	if len(matches) > 0 {
		return true
	}
	matches, _ = filepath.Glob(filepath.Join(stateDir, "rendezvous-*"))
	return len(matches) > 0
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
