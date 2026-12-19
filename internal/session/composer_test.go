// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2 — the composer
// evidence chain's integration proof: a real PTY running a real compiled
// binary whose --version satisfies the devin pin and whose runtime shape
// is the devin composer's measured one (raw-mode, echo-off, the bare '>'
// input row with cursor), classified through the same evidence path the
// server uses. The binary MUST be real: the pin link measures the
// running process's own kernel inode invocation-time, so an argv0-spoofed
// interpreter (the previous fixture shape) measures the interpreter —
// which is exactly the target-correctness the chain exists to enforce.
package session

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/inserttext"
)

// fakeComposerSrcTmpl is the measured devin composer shape as a
// compilable binary: raw mode, echo suppressed, the bare '>' input row —
// plus a --version answer the devin pin extraction accepts. The version
// is baked at compile time because the probe executes the binary with a
// scrubbed environment — exactly as production tools carry their
// versions in the binary, not the environment.
const fakeComposerSrcTmpl = `package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("devin VERSION_TOKEN")
		return
	}
	var t syscall.Termios
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5401, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	t.Lflag &^= 0xA // ICANON|ECHO
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5402, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	fmt.Print("working setup line\r\n\r\n> ")
	for {
		time.Sleep(time.Hour)
	}
}
`

// buildFakeComposer compiles the fixture with the version baked in —
// the measurement under test is exactly which binary the process runs,
// so the binary must be the real carrier of its version.
func buildFakeComposer(t *testing.T, version string) string {
	t.Helper()
	tmp := t.TempDir()
	srcPath := filepath.Join(tmp, "main.go")
	src := strings.Replace(fakeComposerSrcTmpl, "VERSION_TOKEN", version, 1)
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	exePath := filepath.Join(tmp, "devin")
	cmd := exec.Command("go", "build", "-o", exePath, srcPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake composer: %v — %s", err, out)
	}
	return exePath
}

func TestInputContextComposerEvidence(t *testing.T) {
	exe := buildFakeComposer(t, "3000.16.0")
	m := inputctxManager(t)

	rec, err := m.Spawn(context.Background(), domain.SpawnRequest{
		Target: "local", Name: "composer", Shell: "/bin/bash",
		Argv: []string{"bash", "-c", "exec " + exe},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	t.Cleanup(func() { _ = m.Kill(context.Background(), rec.ID) })
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}

	// the chain assembles through the real pipeline: gate fires, the
	// foreground matches the devin adapter, the binding lands — then
	// invocation-time re-detection identifies the composer, the proc-exe
	// measurement verifies the pin against the running binary itself,
	// and the evidence preempts the generic raw-mode non-shell denial
	awaitClass(t, s, inserttext.ClassAgentComposer, "")
}

func TestInputContextComposerRequiresVerifiedPin(t *testing.T) {
	// the identical composer shape with a version OUTSIDE the pin
	// constraint — the measurement succeeds, the constraint fails, and
	// the chain must refuse: unverified coverage is not evidence
	exe := buildFakeComposer(t, "9999.0.0")
	m := inputctxManager(t)

	rec, err := m.Spawn(context.Background(), domain.SpawnRequest{
		Target: "local", Name: "composer", Shell: "/bin/bash",
		Argv: []string{"bash", "-c", "exec " + exe},
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	t.Cleanup(func() { _ = m.Kill(context.Background(), rec.ID) })
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cls, _ := s.InputContext(context.Background()); cls == inserttext.ClassAgentComposer {
			t.Fatal("composer positive-classified with a version outside the pin constraint")
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, deny := s.InputContext(context.Background())
	if deny != inserttext.DenyForegroundNotShell {
		t.Fatalf("got denial %q, want foreground_not_shell", deny)
	}
}
