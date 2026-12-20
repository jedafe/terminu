//go:build linux || darwin || freebsd || netbsd || openbsd

package files

// Ref: .teos/sections/07-file-manager.md — fdwalk regression matrix.
// These tests exercise the fd-anchored walking layer DIRECTLY rather
// than through the dispatch: on linux the dispatch reaches openat2 in
// production, so without direct exercise the portable race-proof layer
// would be verified nowhere. The dev host is linux; the layer compiles
// here deliberately so the proofs run in CI shapes, and the same code
// is the primary layer on darwin/BSD and the fallback on pre-5.6
// kernels.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func fdwalkFixture(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func TestFdwalkBasicRoundtrip(t *testing.T) {
	root, _ := fdwalkFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "sub/file.txt")

	wf, err := fdwalkOpenWrite(cp, 0)
	if err != nil {
		t.Fatalf("write open: %v", err)
	}
	if _, err := wf.WriteString("hello"); err != nil {
		t.Fatal(err)
	}
	wf.Close()

	rf, err := fdwalkOpenRead(cp, 0)
	if err != nil {
		t.Fatalf("read open: %v", err)
	}
	buf := make([]byte, 5)
	n, _ := rf.Read(buf)
	rf.Close()
	if string(buf[:n]) != "hello" {
		t.Fatalf("read back %q", buf[:n])
	}

	info, err := fdwalkStatFollow(cp)
	if err != nil {
		t.Fatalf("statFollow: %v", err)
	}
	if info.Size() != 5 {
		t.Fatalf("size %d", info.Size())
	}

	objInfo, err := fdwalkStatObject(cp)
	if err != nil {
		t.Fatalf("statObject: %v", err)
	}
	if objInfo.IsDir() {
		t.Fatal("file stats as directory")
	}

	to := handConfined(root, "sub/renamed.txt")
	if err := fdwalkRename(cp, to); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "sub", "renamed.txt")); err != nil {
		t.Fatalf("renamed object missing: %v", err)
	}

	if err := fdwalkDelete(to, false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "sub", "renamed.txt")); !os.IsNotExist(err) {
		t.Fatalf("object survives delete: %v", err)
	}
}

func TestFdwalkMkdirAndListing(t *testing.T) {
	root, _ := fdwalkFixture(t)
	cp := handConfined(root, "newdir")
	if err := fdwalkMkdir(cp); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	st, err := os.Stat(filepath.Join(root, "newdir"))
	if err != nil || !st.IsDir() {
		t.Fatalf("mkdir result: %v %v", st, err)
	}
	dirCp := handConfined(root, "newdir")
	df, err := fdwalkOpenDir(dirCp)
	if err != nil {
		t.Fatalf("openDir: %v", err)
	}
	df.Close()
}

func TestFdwalkSymlinkInjectionInChainFailsHonestly(t *testing.T) {
	// The fdwalk-specific proof: evaluation saw a symlink-free chain and
	// produced the evaluated spelling real/file; before use, an attacker
	// swaps the intermediate real for a SYMLINK pointing outside. The
	// O_NOFOLLOW anchor refuses with ELOOP-shaped honesty — no escape,
	// no silent service of the wrong object.
	root, outside := fdwalkFixture(t)
	real := filepath.Join(root, "real")
	if err := os.MkdirAll(real, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "file"), []byte("inside"), 0644); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "file")
	if err := os.WriteFile(victim, []byte("outside-truth"), 0644); err != nil {
		t.Fatal(err)
	}
	// The swap: real becomes a symlink to the outside directory.
	if err := os.RemoveAll(real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, real); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "real/file")
	_, err := fdwalkOpenRead(cp, 0)
	if err == nil {
		t.Fatal("read through injected symlink chain SUCCEEDED — fdwalk followed a post-evaluation symlink")
	}
	t.Logf("honest refusal: %v", err)
	// And the write direction must refuse identically — the escape
	// shape that matters most.
	_, werr := fdwalkOpenWrite(cp, 0)
	if werr == nil {
		t.Fatal("write through injected symlink chain SUCCEEDED — confinement failed")
	}
	content, _ := os.ReadFile(victim)
	if string(content) != "outside-truth" {
		t.Fatalf("ESCAPE: outside victim mutated to %q", content)
	}
}

func TestFdwalkWriteNeverLandsOutsideUnderRace(t *testing.T) {
	root, outside := fdwalkFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "swap")
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}

	// Same exploit shape as the kernel race proof: terminal symlink
	// flipping between inside and escape spellings while writes land.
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
		p := &Local{roots: map[string]string{"t": root}}
		rcp, rerr := p.resolve("/t/swap", true)
		if rerr != nil {
			continue
		}
		wf, err := fdwalkOpenWrite(rcp, 0)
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
	content, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "original" {
		t.Fatalf("ESCAPE: outside victim mutated to %q — fdwalk confinement failed", content)
	}
	t.Logf("race survived: %d successful writes, outside victim untouched", writes)
}

func TestFdwalkWriteSurvivesDirectoryComponentSwap(t *testing.T) {
	// The sharper fdwalk mechanics proof: the swap happens INSIDE the
	// evaluated chain — the component the evaluated spelling actually
	// traverses. A real-dir-for-real-dir swap is confined by posix
	// construction (no directory hard links exist, so every real object
	// the in-root attacker can substitute is itself inside the root);
	// a symlink substitution is refused outright. Either way the outside
	// victim must remain byte-identical.
	root, outside := fdwalkFixture(t)
	chain := filepath.Join(root, "chain")
	if err := os.MkdirAll(chain, 0755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		flip := false
		tmpRen := filepath.Join(root, "chain_moved")
		for {
			select {
			case <-stop:
				return
			default:
			}
			if flip {
				// Symlink substitution shape: chain becomes a link out.
				// RemoveAll because the write loop fills the directory
				// shape — a stuck flipper would exercise nothing.
				os.RemoveAll(chain)
				os.Symlink(outside, chain)
			} else {
				// Real-dir substitution: a genuine directory returns.
				os.RemoveAll(chain)
				os.Mkdir(chain, 0755)
			}
			flip = !flip
			_ = tmpRen
		}
	}()

	writes, refused := 0, 0
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		cp := handConfined(root, "chain/w.txt")
		wf, err := fdwalkOpenWrite(cp, 0)
		if err != nil {
			refused++
			continue
		}
		wf.Close()
		writes++
	}
	close(stop)
	wg.Wait()

	content, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "original" {
		t.Fatalf("ESCAPE: outside victim mutated to %q — fdwalk confinement failed under component swap", content)
	}
	if writes+refused == 0 {
		t.Fatal("no attempts exercised")
	}
	t.Logf("component swap survived: %d writes inside, %d honest refusals, victim untouched", writes, refused)
}

func TestFdwalkDefensiveSpellingRejections(t *testing.T) {
	root, _ := fdwalkFixture(t)
	rfd, err := fdwalkOpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rfd }()

	for _, rel := range []string{"../x", "a/../../x", "/abs/x", "a//b", "a/./b"} {
		if _, err := fdwalkPin(rfd, rel, 0, 0); err == nil {
			t.Fatalf("spelling %q walked without refusal", rel)
		}
	}
	// A legitimate clean spelling walks fine.
	if err := os.MkdirAll(filepath.Join(root, "a"), 0755); err != nil {
		t.Fatal(err)
	}
	fd, err := fdwalkPin(rfd, "a", fdwalkDirFlags, 0)
	if err != nil {
		t.Fatalf("legitimate spelling refused: %v", err)
	}
	if fd <= 0 {
		t.Fatalf("pin returned invalid descriptor %d", fd)
	}
}

func TestFdwalkTerminalSymlinkRefusedNotFollowed(t *testing.T) {
	// Evaluation guarantees a symlink-free spelling in the stable state,
	// so a terminal symlink at use time is post-evaluation injection.
	// Read and write must refuse it — never follow, never create through.
	root, outside := fdwalkFixture(t)
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "link")
	if _, err := fdwalkOpenRead(cp, 0); err == nil {
		t.Fatal("read followed a terminal symlink")
	}
	if _, err := fdwalkOpenWrite(cp, 0); err == nil {
		t.Fatal("write followed a terminal symlink")
	}
	// statFollow refuses with the shifted-resolution verdict.
	_, err := fdwalkStatFollow(cp)
	if !errors.Is(err, errResolutionShifted) && err == nil {
		t.Fatal("statFollow followed a terminal symlink")
	}
	content, _ := os.ReadFile(victim)
	if string(content) != "original" {
		t.Fatalf("ESCAPE: victim mutated to %q", content)
	}
}

func TestFdwalkDeleteRemovesSymlinkObjectNotTarget(t *testing.T) {
	root, outside := fdwalkFixture(t)
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "link")
	if err := fdwalkDelete(cp, false); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("link survives: %v", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("TARGET DELETED — escape through object delete: %v", err)
	}
}

func TestFdwalkRecursiveDeleteNeverFollowsSymlink(t *testing.T) {
	root, outside := fdwalkFixture(t)
	tree := filepath.Join(root, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	// A symlink inside the tree pointing outside: recursive delete must
	// remove the link object and never descend.
	if err := os.Symlink(outside, filepath.Join(tree, "sub", "escape")); err != nil {
		t.Fatal(err)
	}
	cp := handConfined(root, "tree")
	if err := fdwalkDelete(cp, true); err != nil {
		t.Fatalf("recursive delete: %v", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("outside victim harmed by recursive delete: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside directory harmed: %v", err)
	}
}

func TestFdwalkRenameNeverReplaces(t *testing.T) {
	root, _ := fdwalkFixture(t)
	if err := os.WriteFile(filepath.Join(root, "src"), []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dst"), []byte("target-truth"), 0644); err != nil {
		t.Fatal(err)
	}
	from := handConfined(root, "src")
	to := handConfined(root, "dst")
	err := fdwalkRename(from, to)
	if !errors.Is(err, ErrExist) {
		t.Fatalf("rename onto existing target: %v — want ErrExist", err)
	}
	content, _ := os.ReadFile(filepath.Join(root, "dst"))
	if string(content) != "target-truth" {
		t.Fatalf("target replaced despite refusal: %q", content)
	}
	// Missing source refuses honestly.
	missing := handConfined(root, "missing")
	free := handConfined(root, "free")
	if err := fdwalkRename(missing, free); !errors.Is(err, ErrNotExist) {
		t.Fatalf("rename of missing source: %v — want ErrNotExist", err)
	}
}

func TestFdwalkRenameAcrossDirectoriesInsideRoot(t *testing.T) {
	root, _ := fdwalkFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "b"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "file"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	from := handConfined(root, "a/file")
	to := handConfined(root, "b/file")
	if err := fdwalkRename(from, to); err != nil {
		t.Fatalf("cross-directory rename: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "b", "file")); err != nil {
		t.Fatalf("object missing at target: %v", err)
	}
}

func TestFdwalkHardlinkGateApplies(t *testing.T) {
	root, outside := fdwalkFixture(t)
	victim := filepath.Join(outside, "shared.txt")
	if err := os.WriteFile(victim, []byte("shared"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linked.txt")
	if err := os.Link(victim, link); err != nil {
		t.Skipf("host filesystem refuses hard links: %v", err)
	}
	cp := handConfined(root, "linked.txt")
	_, err := fdwalkOpenWrite(cp, 0)
	if !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("multiply-linked write: %v — want ErrEscapesRoot", err)
	}
}

func TestFdwalkMissingIntermediateFailsHonestly(t *testing.T) {
	root, _ := fdwalkFixture(t)
	cp := handConfined(root, "gone/deeper/file")
	if _, err := fdwalkOpenWrite(cp, 0); !errors.Is(err, ErrNotExist) {
		t.Fatalf("write through missing chain: %v — want ErrNotExist", err)
	}
}

func TestFdwalkStatRootItself(t *testing.T) {
	root, _ := fdwalkFixture(t)
	cp := handConfined(root, ".")
	info, err := fdwalkStatObject(cp)
	if err != nil {
		t.Fatalf("root object stat: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("root does not stat as directory")
	}
	finfo, err := fdwalkStatFollow(cp)
	if err != nil {
		t.Fatalf("root follow stat: %v", err)
	}
	if !finfo.IsDir() {
		t.Fatal("root follow-stat not a directory")
	}
}

func TestFdwalkBigTreeRecursiveDelete(t *testing.T) {
	root, _ := fdwalkFixture(t)
	tree := filepath.Join(root, "tree")
	for d := 0; d < 20; d++ {
		dir := filepath.Join(tree, fmt.Sprintf("d%02d", d))
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 20; f++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d", f)), []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	cp := handConfined(root, "tree")
	if err := fdwalkDelete(cp, true); err != nil {
		t.Fatalf("big tree delete: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Fatalf("tree survives: %v", err)
	}
}
