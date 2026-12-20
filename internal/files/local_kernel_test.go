//go:build linux

package files

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Ref: .teos/sections/07-file-manager.md — kernel-enforced confinement.
// These tests prove the openat2 layer independently of the eager
// userspace evaluation: confinedPath values here are constructed by hand
// with symlink-shaped evalRel spellings, which the eager layer would
// never emit. If the kernel layer enforces, escape-shaped resolution
// dies at the syscall; if it silently fell back to evaluate-then-use,
// these tests would pass vacuously — the probe assertion guards that.

func requireKernelLayer(t *testing.T) {
	t.Helper()
	if !openat2Supported() {
		t.Skip("kernel confinement unavailable on this host — enforcement untestable")
	}
}

// handConfined builds a confinedPath bypassing resolve() entirely —
// callers decide the evalRel spelling, including hostile shapes.
func handConfined(root, evalRel string) confinedPath {
	return confinedPath{
		lexical:       filepath.Join(root, filepath.FromSlash(evalRel)),
		root:          root,
		evalRel:       filepath.FromSlash(evalRel),
		evalParentRel: filepath.Dir(filepath.FromSlash(evalRel)),
		base:          filepath.Base(filepath.FromSlash(evalRel)),
	}
}

func kernelFixture(t *testing.T) (root, outside string) {
	t.Helper()
	dir := t.TempDir()
	root = filepath.Join(dir, "root")
	outside = filepath.Join(dir, "outside")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top secret"), 0644); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func TestKernelRejectsEscapeChainBypassingEagerLayer(t *testing.T) {
	requireKernelLayer(t)
	root, outside := kernelFixture(t)
	// A symlink inside root pointing outside — the eager layer would
	// reject this spelling outright, so feeding it directly to the fd
	// layer isolates kernel enforcement as the sole guard.
	if err := os.Symlink(outside, filepath.Join(root, "esc")); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "esc/secret.txt")

	if _, err := openReadFd(cp, 0); !errors.Is(err, ErrEscapesRoot) {
		t.Errorf("read through escape chain: want ErrEscapesRoot, got %v", err)
	}
	if wf, err := openWriteFd(cp, 0); err == nil {
		wf.Close()
		t.Errorf("write through escape chain: want ErrEscapesRoot, got nil")
	} else if !errors.Is(err, ErrEscapesRoot) {
		t.Errorf("write through escape chain: want ErrEscapesRoot, got %v", err)
	}
	if _, err := statFollowFd(cp); !errors.Is(err, ErrEscapesRoot) {
		t.Errorf("statfollow through escape chain: want ErrEscapesRoot, got %v", err)
	}
	if _, err := openDirFd(cp); !errors.Is(err, ErrEscapesRoot) {
		t.Errorf("open dir through escape chain: want ErrEscapesRoot, got %v", err)
	}
}

func TestKernelAdmitsInsideRelativeSymlinkTraversal(t *testing.T) {
	requireKernelLayer(t)
	root, _ := kernelFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real", "deep.txt"), []byte("inside"), 0644); err != nil {
		t.Fatal(err)
	}
	// Inside-pointing relative links must keep working — legitimate
	// operator shapes depend on them, and BENEATH follows them natively.
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "link/deep.txt")
	f, err := openReadFd(cp, 0)
	if err != nil {
		t.Fatalf("inside symlink traversal must work: %v", err)
	}
	defer f.Close()
	buf := make([]byte, 16)
	n, _ := f.Read(buf)
	if string(buf[:n]) != "inside" {
		t.Errorf("read through inside link = %q, want %q", buf[:n], "inside")
	}
}

func TestKernelWriteNeverLandsOutsideUnderRace(t *testing.T) {
	requireKernelLayer(t)
	root, outside := kernelFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "swap")
	outsideVictim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(outsideVictim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}

	// The exploit shape: an attacker inside the root flips a symlink
	// between a legitimate inside target and an escape target while the
	// provider writes. Userspace evaluate-then-use would open the escape
	// target whenever the flip lands between the two instants; the
	// kernel layer makes resolution atomic with the open, so no
	// interleaving can ever produce an outside write.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		flip := false
		for {
			select {
			case <-stop:
				return
			default:
			}
			os.Remove(target)
			if flip {
				os.Symlink(filepath.Join("..", "outside", "victim.txt"), target)
			} else {
				os.Symlink("real/inside.txt", target)
			}
			flip = !flip
		}
	}()

	writes := 0
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		// Resolve through the REAL provider path — the eager layer runs,
		// then the fd layer enforces whatever the path is at open time.
		p := &Local{roots: map[string]string{"t": root}}
		rcp, rerr := p.resolve("/t/swap", true)
		if rerr != nil {
			continue
		}
		wf, err := openWriteFd(rcp, 0)
		if err == nil {
			wf.Close()
			writes++
		}
	}
	close(stop)
	wg.Wait()

	if writes == 0 {
		t.Fatal("no successful writes — test did not exercise the race")
	}
	content, err := os.ReadFile(outsideVictim)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "original" {
		t.Fatalf("ESCAPE: outside victim mutated to %q — kernel confinement failed", content)
	}
	t.Logf("race survived: %d successful writes, outside victim untouched", writes)
}

func TestKernelRecursiveDeleteNeverFollowsSymlinkSwap(t *testing.T) {
	requireKernelLayer(t)
	root, outside := kernelFixture(t)
	victimDir := filepath.Join(outside, "victimdir")
	if err := os.MkdirAll(victimDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victimDir, "precious.txt"), []byte("keep me"), 0644); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(root, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "sub", "file.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	// Plant an escape symlink inside the tree. Lexical RemoveAll would
	// delete the link as an object; the fd walk must do the same —
	// and under no interleaving may it descend through it.
	if err := os.Symlink(victimDir, filepath.Join(tree, "sub", "planted")); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "tree")
	if err := deleteFd(cp, true); err != nil {
		t.Fatalf("recursive delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(victimDir, "precious.txt")); err != nil {
		t.Fatalf("ESCAPE: recursive delete reached outside the root: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("tree itself should be deleted, err=%v", err)
	}
}

func TestKernelDeleteRemovesSymlinkObjectNotTarget(t *testing.T) {
	requireKernelLayer(t)
	root, _ := kernelFixture(t)
	if err := os.WriteFile(filepath.Join(root, "real.txt"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "link")
	if err := deleteFd(cp, false); err != nil {
		t.Fatalf("delete link object: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "real.txt")); err != nil {
		t.Fatal("delete followed the symlink — target is gone, object semantics broken")
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !os.IsNotExist(err) {
		t.Fatal("the link object itself should be gone")
	}
}

func TestKernelDanglingSymlinkObjectOps(t *testing.T) {
	requireKernelLayer(t)
	root, _ := kernelFixture(t)
	if err := os.Symlink("missing-target", filepath.Join(root, "dangle")); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "dangle")
	// Stat is lstat truth: the dangling link object exists and stats fine.
	info, err := statObjectFd(cp)
	if err != nil {
		t.Fatalf("stat dangling object: %v", err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("dangling object must stat as a symlink")
	}
	// Delete object-level on the dangling link works.
	if err := deleteFd(cp, false); err != nil {
		t.Fatalf("delete dangling object: %v", err)
	}
}

func TestKernelRenameAcrossDirectoriesInsideRoot(t *testing.T) {
	requireKernelLayer(t)
	root, _ := kernelFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "b"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "f.txt"), []byte("moved"), 0644); err != nil {
		t.Fatal(err)
	}
	cpFrom := handConfined(root, "a/f.txt")
	cpTo := handConfined(root, "b/f.txt")
	if err := renameFd(cpFrom, cpTo); err != nil {
		t.Fatalf("rename: %v", err)
	}
	content, err := os.ReadFile(filepath.Join(root, "b", "f.txt"))
	if err != nil || string(content) != "moved" {
		t.Fatalf("renamed content: %q err=%v", content, err)
	}
	// Never-replaces enforcement.
	if err := os.WriteFile(filepath.Join(root, "a", "f.txt"), []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := renameFd(cpFrom, cpTo); !errors.Is(err, ErrExist) {
		t.Fatalf("rename over existing must be ErrExist, got %v", err)
	}
}

func TestKernelDotDotEscapeRejected(t *testing.T) {
	requireKernelLayer(t)
	root, _ := kernelFixture(t)
	// A hand-built path with .. popping above the confined root — eager
	// lexical rejection never runs here, so the kernel is the sole guard.
	cp := handConfined(root, "../outside/secret.txt")
	if _, err := openReadFd(cp, 0); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf(".. escape: want ErrEscapesRoot, got %v", err)
	}
}

func TestKernelMkdirInsideRoot(t *testing.T) {
	requireKernelLayer(t)
	root, _ := kernelFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "parent"), 0755); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "parent/child")
	if err := mkdirFd(cp); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	st, err := os.Stat(filepath.Join(root, "parent", "child"))
	if err != nil || !st.IsDir() {
		t.Fatalf("created dir missing: %v", err)
	}
}

func TestKernelErrorMessagesStayHonest(t *testing.T) {
	requireKernelLayer(t)
	root, outside := kernelFixture(t)
	if err := os.Symlink(outside, filepath.Join(root, "esc")); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "esc/secret.txt")
	_, err := openReadFd(cp, 0)
	if err == nil {
		t.Fatal("escape must fail")
	}
	// The mapped error must not leak kernel-internal noise across the
	// contract boundary — ErrEscapesRoot wrapping is the honest shape.
	if !strings.Contains(err.Error(), "confined root") && !errors.Is(err, ErrEscapesRoot) {
		t.Errorf("error shape unexpected: %v", err)
	}
}

func TestKernelWriteSurvivesDirectoryComponentSwap(t *testing.T) {
	requireKernelLayer(t)
	root, outside := kernelFixture(t)
	// The sharpest exploit shape: "work" is a REAL directory at
	// evaluation time, so userspace evaluation honestly resolves
	// work/file.txt to itself. The attacker then swaps the directory
	// itself for an escaping symlink between evaluation and use. No
	// userspace layer can close this — only resolution-atomic-with-use
	// can.
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "file.txt"), []byte("inside data"), 0644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	spare := filepath.Join(root, "work-spare")
	if err := os.MkdirAll(spare, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(spare, "file.txt"), []byte("spare data"), 0644); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		swap := filepath.Join(root, "work-swapped-away")
		for {
			select {
			case <-stop:
				return
			default:
			}
			// Flip: real dir <-> escape symlink, as fast as the fs allows.
			if err := os.Rename(work, swap); err == nil {
				os.Symlink(filepath.Join("..", "outside"), work)
				os.Remove(work)
				os.Rename(swap, work)
			}
		}
	}()

	writes := 0
	escapesRejected := 0
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		p := &Local{roots: map[string]string{"t": root}}
		rcp, rerr := p.resolve("/t/work/file.txt", true)
		if rerr != nil {
			continue
		}
		wf, err := openWriteFd(rcp, 0)
		if err == nil {
			wf.Close()
			writes++
		} else if errors.Is(err, ErrEscapesRoot) {
			escapesRejected++
		}
	}
	close(stop)
	wg.Wait()

	content, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "original" {
		t.Fatalf("ESCAPE: outside victim mutated to %q — kernel confinement failed", content)
	}
	if writes+escapesRejected == 0 {
		t.Fatal("test exercised nothing")
	}
	t.Logf("dir-swap race survived: %d writes landed inside, %d escape attempts kernel-rejected, victim untouched", writes, escapesRejected)
}
