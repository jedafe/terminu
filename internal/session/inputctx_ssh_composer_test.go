//go:build linux

// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2+A8 — the SSH
// composer proof. The fixture crosses the real SSH wire for everything:
// the session shell runs on a kernel PTY behind the in-process server,
// the invocation probes execute as genuine remote commands, and the
// composer detection reads the central screen mirror fed by real output.
// Nothing is fixture-shaped evidence — only the network is short.
package session

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/inserttext"
)

// sshFakeComposer is the same stdlib-only composer simulation the node
// e2e uses: raw-mode echo-off line discipline, a bare `>` input row with
// the cursor parked on it, and a --version answer inside the devin pin
// constraint. The process must stay the shell's CHILD — SSH correlation
// binds by the root shell's argv, and exec-replacement would mutate it
// away exactly as the correlation contract documents.
const sshFakeComposer = `package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("devin 3000.16.0")
		return
	}
	var t syscall.Termios
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5401, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	t.Lflag &^= 0xA // ICANON|ECHO
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5402, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	fmt.Print("Composing a session.\r\n\r\n>")
	for {
		time.Sleep(time.Hour)
	}
}
`

func buildSSHFakeComposer(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "main.go"), []byte(sshFakeComposer), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(tmp, "devin")
	cmd := exec.Command("go", "build", "-o", exe, filepath.Join(tmp, "main.go"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile fake composer: %v — %s", err, out)
	}
	return exe
}

// The flagship SSH composer proof: every link of the chain is real and
// invocation-time — correlation binds the session root, the foreground
// resolves to the composer, the version probe executes the endpoint
// binary's own kernel inode through the wire, and the frozen central
// mirror yields the freetext waiting state. No pipeline binding is
// required: the chain is zero-staleness by construction (amendment A8)
// — a cached gate evaluation is never evidence.
func TestInputContextSSHAgentComposer(t *testing.T) {
	exe := buildSSHFakeComposer(t)
	rig := newSSHIctxRig(t)
	s := rig.spawn(t)
	time.Sleep(500 * time.Millisecond)
	// child of the shell, never exec — correlation needs the root's argv
	if err := s.Write([]byte(exe + "\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	// the composer must have drawn its screen and own the foreground;
	// the invocation-time chain itself is what proves the rest
	time.Sleep(1200 * time.Millisecond)
	awaitClass(t, s, inserttext.ClassAgentComposer, "")
}

// The gate proof: the identical composer shape with a version outside
// the pin constraint never positive-classifies — target-correct version
// evidence is a hard link, not a garnish.
func TestInputContextSSHComposerBadVersionDenies(t *testing.T) {
	tmp := t.TempDir()
	bad := `package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--version" {
		fmt.Println("devin 2999.0.0")
		return
	}
	var t syscall.Termios
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5401, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	t.Lflag &^= 0xA
	syscall.Syscall6(syscall.SYS_IOCTL, 0, 0x5402, uintptr(unsafe.Pointer(&t)), 0, 0, 0)
	fmt.Print("Composing a session.\r\n\r\n>")
	for {
		time.Sleep(time.Hour)
	}
}
`
	if err := os.WriteFile(filepath.Join(tmp, "main.go"), []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(tmp, "devin")
	cmd := exec.Command("go", "build", "-o", exe, filepath.Join(tmp, "main.go"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v — %s", err, out)
	}

	rig := newSSHIctxRig(t)
	s := rig.spawn(t)
	time.Sleep(500 * time.Millisecond)
	if err := s.Write([]byte(exe + "\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	// raw non-shell foreground — the base denial — and crucially NOT
	// the composer class, because the pin constraint fails. The
	// positive-control pairing with the flagship test is what gives the
	// gate teeth: same shape, same chain, only the endpoint-reported
	// version differs — so the denial here is provably the version
	// link failing, not some upstream absence.
	awaitClass(t, s, "", inserttext.DenyForegroundNotShell)
	class, _ := s.InputContext(context.Background())
	if class == inserttext.ClassAgentComposer {
		t.Fatalf("composer class with an out-of-constraint version — the chain is broken")
	}
}
