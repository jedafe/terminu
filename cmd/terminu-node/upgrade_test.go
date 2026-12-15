package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeArtifact writes an executable that answers build-facts with the
// given protocol range — the same self-report the real binary emits.
func fakeArtifact(t *testing.T, dir string, protoMin, protoMax int) string {
	t.Helper()
	path := filepath.Join(dir, "candidate-node")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = build-facts ]; then echo '{\"version\":\"v9.9.9\",\"host_protocol\":{\"min\":" +
		itoa(protoMin) + ",\"max\":" + itoa(protoMax) + "}}'; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(path, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := ""
	for n > 0 {
		digits = string(rune('0'+n%10)) + digits
		n /= 10
	}
	return digits
}

// setupTarget points the install seam at a scratch binary path.
func setupTarget(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, "terminu-node")
	if err := os.WriteFile(target, []byte("old-binary"), 0755); err != nil {
		t.Fatal(err)
	}
	orig := upgradeTarget
	upgradeTarget = func() (string, error) { return target, nil }
	t.Cleanup(func() { upgradeTarget = orig })
	return target
}

// Ref: §15 — verification is mandatory: no digest at all means refusal
// before anything is installed.
func TestUpgradeNoDigestRefuses(t *testing.T) {
	setupTarget(t)
	dir := t.TempDir()
	artifact := fakeArtifact(t, dir, 1, 1)
	if err := runUpgrade([]string{artifact}); err == nil {
		t.Fatal("unverifiable artifact must refuse — verification is mandatory")
	}
}

func TestUpgradeDigestMismatchRefuses(t *testing.T) {
	target := setupTarget(t)
	dir := t.TempDir()
	artifact := fakeArtifact(t, dir, 1, 1)
	if err := runUpgrade([]string{artifact, "--digest", strings.Repeat("0", 64)}); err == nil {
		t.Fatal("digest mismatch must refuse")
	}
	body, _ := os.ReadFile(target)
	if string(body) != "old-binary" {
		t.Fatal("refusal must happen before any install mutation")
	}
}

// The companion sidecar supplies verification when no explicit flag does —
// the operator-facing flow the release layout implies.
func TestUpgradeSidecarDigestInstalls(t *testing.T) {
	target := setupTarget(t)
	dir := t.TempDir()
	artifact := fakeArtifact(t, dir, 1, 1)
	body, _ := os.ReadFile(artifact)
	sum := sha256.Sum256(body)
	if err := os.WriteFile(artifact+".sha256", []byte(hex.EncodeToString(sum[:])+"  candidate-node\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := runUpgrade([]string{artifact}); err != nil {
		t.Fatalf("verified upgrade must install: %v", err)
	}
	installed, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(installed) != string(body) {
		t.Fatal("installed bytes must be exactly the verified artifact")
	}
	// no unit exists in the test environment — foreground honesty
	// (the restart-required path) is what executed; no failure resulted
}

// An artifact that cannot report build facts is not a terminu-node binary
// — installing it would brick the node.
func TestUpgradeNonNodeArtifactRefuses(t *testing.T) {
	setupTarget(t)
	dir := t.TempDir()
	bogus := filepath.Join(dir, "random-binary")
	if err := os.WriteFile(bogus, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("#!/bin/sh\nexit 1\n"))
	if err := runUpgrade([]string{bogus, "--digest", hex.EncodeToString(sum[:])}); err == nil {
		t.Fatal("an artifact that cannot report build facts must refuse")
	}
}

func TestUninstallRequiresModeAndConfirmation(t *testing.T) {
	if err := runUninstall([]string{}); err == nil {
		t.Fatal("mode is required — no implicit destruction")
	}
	if err := runUninstall([]string{"--mode", "purge"}); err == nil {
		t.Fatal("confirmation is required — the removal plan is the confirmation surface")
	}
	if err := runUninstall([]string{"--mode", "delete"}); err == nil {
		t.Fatal("mode vocabulary is exact")
	}
}
