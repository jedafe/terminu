//go:build linux

// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2 — the pin evidence
// cache discipline. The regression this pins: measurements are keyed by
// shared inode, so a negative cache entry written for one session's
// dying process suppressed every healthy sibling running the same binary
// for the whole retry window — cross-session poisoning from an event
// that taught nothing about the inode.
package session

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/proc"
)

// buildBlockingVersionTool compiles a fixture whose --version mode blocks
// until the release file exists — the deterministic window in which the
// test kills the measured process — and whose no-arg mode idles alive.
func buildBlockingVersionTool(t *testing.T, releasePath string) string {
	t.Helper()
	tmp := t.TempDir()
	src := fmt.Sprintf(`package main

import (
	"fmt"
	"os"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		for {
			if _, err := os.Stat(%q); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		fmt.Println("tool 1.5.0")
		return
	}
	for {
		time.Sleep(time.Hour)
	}
}
`, releasePath)
	srcPath := filepath.Join(tmp, "main.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	exePath := filepath.Join(tmp, "toolbin")
	cmd := exec.Command("go", "build", "-o", exePath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fixture: %v — %s", err, out)
	}
	return exePath
}

func TestVerifyProcessPinDyingProcessDoesNotPoisonSharedInodeCache(t *testing.T) {
	releasePath := filepath.Join(t.TempDir(), "release")
	exe := buildBlockingVersionTool(t, releasePath)

	// Two sibling processes, one inode — the shared-cache shape.
	spawn := func(t *testing.T) int {
		cmd := exec.Command(exe)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return cmd.Process.Pid
	}
	pidA := spawn(t)
	pidB := spawn(t)

	m := procPinTestManager(t)
	pin := adapter.AdapterPin{Tool: "blocktool", Constraint: ">=1.0"}

	// Probe A: the version child blocks inside the measurement window.
	result := make(chan bool, 1)
	go func() { result <- m.verifyProcessPin(pin, pidA) }()

	// Wait for the measurement to be in flight — the probe child is
	// blocked in --version, so the window stays open until released.
	time.Sleep(400 * time.Millisecond)

	// The measured process dies inside its own measurement — exactly the
	// instability that teaches nothing about the inode.
	if err := syscall.Kill(pidA, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	select {
	case verified := <-result:
		if verified {
			t.Fatal("a process dead before measurement completion verified — the identity guard failed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("probe never completed after release")
	}

	// The invalid measurement must leave no cache entry at all.
	exePath, ident, ok := proc.ExeIdentity(pidB)
	if !ok {
		t.Fatal("sibling identity unresolvable")
	}
	_ = exePath
	m.procPins.mu.Lock()
	_, cached := m.procPins.entries[procPinCacheKey(pin.Tool, ident)]
	m.procPins.mu.Unlock()
	if cached {
		t.Fatal("invalid measurement wrote a cache entry — sibling sessions are poisoned for the retry window")
	}

	// The healthy sibling must probe fresh and verify immediately —
	// under the regression the poisoned entry answered unknown inside
	// the retry window instead.
	if !m.verifyProcessPin(pin, pidB) {
		t.Fatal("healthy sibling failed to verify — the dying process poisoned the shared inode cache")
	}
}

func TestVerifyProcessPinUnprobeableBinaryCachesRetryBoundedNegative(t *testing.T) {
	// The complement discipline: a measurement that DID complete against
	// intact identity but yielded no version is inode-level truth and
	// must cache — otherwise every scan re-executes a probe that can
	// never succeed. /usr/bin/true prints nothing under any argv, but a
	// long-lived true process cannot exist; the reachable deterministic
	// shape is the blocking fixture with the release file present but
	// an impossible version pattern.
	releasePath := filepath.Join(t.TempDir(), "release")
	exe := buildBlockingVersionTool(t, releasePath)
	if err := os.WriteFile(releasePath, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	pid := cmd.Process.Pid

	m := procPinTestManager(t)
	// the fixture prints "tool 1.5.0"; a pattern that cannot match makes
	// the measured binary unversionable — with the identity intact.
	pin := adapter.AdapterPin{Tool: "blocktool", Constraint: ">=1.0", VersionPattern: `zzz(\d+)\.(\d+)`}
	if m.verifyProcessPin(pin, pid) {
		t.Fatal("unversionable binary verified — extraction is broken")
	}
	_, ident, ok := proc.ExeIdentity(pid)
	if !ok {
		t.Fatal("identity unresolvable")
	}
	m.procPins.mu.Lock()
	entry, cached := m.procPins.entries[procPinCacheKey(pin.Tool, ident)]
	m.procPins.mu.Unlock()
	if !cached {
		t.Fatal("completed-but-unversionable measurement left no negative cache — every scan would re-probe")
	}
	if entry.eternal {
		t.Fatal("a negative cached as eternal — transiently-broken binaries could never re-prove")
	}
}
