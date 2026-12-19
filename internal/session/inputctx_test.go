// Ref: .teos/adr/ADR-015-insert-no-enter.md — the classifier's integration
// proof: real shells on real PTYs, classified through the same evidence
// path the server uses. The taxonomy claims are measured facts — these
// tests pin them against the actual programs operators run.
package session

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/inserttext"
)

func inputctxManager(t *testing.T) *Manager {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return NewManager(&config.Config{
		DataDir:         t.TempDir(),
		LocalTargetMode: "container",
		SessionBufferKB: 64,
		QuiescenceMS:    80,
		ScanBottomRows:  12,
		MaxSessions:     8,
	}, gen.New(d), NewEventBus())
}

// terminateAndWait ends a test session only after its read loop has
// drained and persisted scrollback. Manager.Kill is intentionally async
// production semantics; without waiting here, t.TempDir can remove the
// data directory underneath the persistence goroutine and turn correct
// production behavior into a cleanup flake.
func terminateAndWait(t *testing.T, m *Manager, s *ptySession) {
	t.Helper()
	select {
	case <-s.readDone:
		return // the process died on its own before cleanup
	default:
	}
	if lt, ok := s.tio.(*localTermio); ok {
		// Test cleanup needs prompt process-tree death, not the production
		// terminate grace semantics. creack/pty makes the child a session
		// leader, so the negative pid is exactly this terminal's process
		// group; killing it also reaps foreground readers (cat/python)
		// that would otherwise hold the slave open past TempDir cleanup.
		_ = syscall.Kill(-lt.cmd.Process.Pid, syscall.SIGKILL)
		_ = lt.cmd.Process.Kill()
	} else {
		_ = m.Kill(context.Background(), s.rec.ID)
	}
	select {
	case <-s.readDone:
	case <-time.After(5 * time.Second):
		t.Errorf("test session did not drain after termination")
	}
}

func spawnShell(t *testing.T, m *Manager, shell string) *ptySession {
	t.Helper()
	rec, err := m.Spawn(context.Background(), domain.SpawnRequest{
		Target: "local", Name: "ictx", Shell: shell,
	})
	if err != nil {
		t.Fatalf("spawn %s: %v", shell, err)
	}
	s, err := m.Attach(rec.ID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	t.Cleanup(func() { terminateAndWait(t, m, s) })
	return s
}

// awaitClass polls the classifier until it yields the wanted outcome or
// the deadline passes — shell startup and builtin invocation are real
// process scheduling, not instant state.
func awaitClass(t *testing.T, s *ptySession, wantClass inserttext.Class, wantDeny inserttext.Denial) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		cls, deny := s.InputContext(context.Background())
		if cls == wantClass && deny == wantDeny {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	cls, deny := s.InputContext(context.Background())
	t.Fatalf("classification never reached (%q,%q) — last (%q,%q)", wantClass, wantDeny, cls, deny)
}

func TestInputContextShellLineEditing(t *testing.T) {
	m := inputctxManager(t)
	for _, shell := range []string{"/bin/zsh", "/bin/bash"} {
		s := spawnShell(t, m, shell)
		// measured: interactive zsh ZLE / bash readline sit in character
		// mode with echo suppressed — the positive evidence shape
		awaitClass(t, s, inserttext.ClassShellLineEditing, "")
	}
}

func TestInputContextCanonicalReaders(t *testing.T) {
	m := inputctxManager(t)
	// fish measured canonical at the moments probed — the kernel line
	// buffer is the safety mechanism regardless of the reader
	s := spawnShell(t, m, "/bin/fish")
	awaitClass(t, s, inserttext.ClassCanonicalInput, "")

	// a shell `read` builtin drops the terminal to canonical echo — the
	// class follows the line discipline, not the process identity
	z := spawnShell(t, m, "/bin/zsh")
	awaitClass(t, z, inserttext.ClassShellLineEditing, "")
	if err := z.Write([]byte("read x\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitClass(t, z, inserttext.ClassCanonicalInput, "")
}

func TestInputContextImmediateKeyDenies(t *testing.T) {
	m := inputctxManager(t)
	z := spawnShell(t, m, "/bin/zsh")
	awaitClass(t, z, inserttext.ClassShellLineEditing, "")
	// read -k is the measured immediate-key shape: raw WITH echo — bytes
	// would be consumed key-by-key the moment they arrive
	if err := z.Write([]byte("read -k kk\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitClass(t, z, "", inserttext.DenyImmediateKey)
}

func TestInputContextRawNonShellDenies(t *testing.T) {
	m := inputctxManager(t)
	z := spawnShell(t, m, "/bin/zsh")
	awaitClass(t, z, inserttext.ClassShellLineEditing, "")
	// a character-wise non-shell reader — the TUI shape. python sets the
	// terminal raw itself, so the foreground is not a shell and nothing
	// else matters.
	if err := z.Write([]byte("python3 -c 'import tty,sys; tty.setraw(0); sys.stdin.read(1)'\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitClass(t, z, "", inserttext.DenyForegroundNotShell)
}

func TestInputContextAltScreenDenies(t *testing.T) {
	m := inputctxManager(t)
	z := spawnShell(t, m, "/bin/zsh")
	awaitClass(t, z, inserttext.ClassShellLineEditing, "")
	// entering the alternate screen is full-screen-TUI evidence whatever
	// the line discipline says — denial outranks every positive shape
	if err := z.Write([]byte("printf '\\x1b[?1049h'\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	awaitClass(t, z, "", inserttext.DenyAltScreen)
}
