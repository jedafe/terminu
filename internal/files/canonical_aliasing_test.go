package files

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Ref: .teos/sections/07-file-manager.md — resolution-aware dedupe keys.
// The regression matrix for the symlink-shaped aliasing residual: two
// spellings whose bytes flow to one object must share a key, because the
// live-target invariant is the only thing standing between aliased
// concurrent transfers and split-write corruption.

func TestLocalCanonicalKeysResolveSymlinkAliasing(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real", "file.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	prov, err := NewLocal(map[string]string{"t": root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	direct := prov.CanonicalPath(ctx, "/t/real/file.txt")
	aliased := prov.CanonicalPath(ctx, "/t/link/file.txt")
	if direct != aliased {
		t.Errorf("aliased spellings key differently: %q vs %q — the corruption direction stays open", direct, aliased)
	}

	// Deeper chain: link-in-the-middle plus lexical noise.
	noisy := prov.CanonicalPath(ctx, "/t/./link//file.txt")
	if noisy != direct {
		t.Errorf("noisy aliased spelling keys as %q, want %q", noisy, direct)
	}
}

func TestLocalCanonicalKeysNonexistentTailThroughSymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	prov, err := NewLocal(map[string]string{"t": root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// The upload-aliasing case: the file does not exist yet, but its
	// parent chain resolves — the deepest-existing-ancestor evaluation
	// must still see both spellings as one target.
	direct := prov.CanonicalPath(ctx, "/t/real/newfile.txt")
	aliased := prov.CanonicalPath(ctx, "/t/link/newfile.txt")
	if direct != aliased {
		t.Errorf("nonexistent-tail aliasing invisible: %q vs %q — concurrent uploads to one file would both pass dedupe", direct, aliased)
	}
}

func TestLocalCanonicalKeysEscapeThroughSymlinkKeysLexically(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	outside := filepath.Join(dir, "outside")
	os.MkdirAll(root, 0755)
	os.MkdirAll(outside, 0755)
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "outside"), filepath.Join(root, "esc")); err != nil {
		t.Fatal(err)
	}
	prov, err := NewLocal(map[string]string{"t": root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// A spelling that resolves outside the root can never transfer —
	// it keys lexically, distinct per spelling, squatting on nothing.
	esc := prov.CanonicalPath(ctx, "/t/esc/secret")
	if esc == prov.CanonicalPath(ctx, "/t/secret") {
		t.Error("escape-through-symlink squats on an inside key")
	}
}

func TestLocalCanonicalKeysDanglingInsideSymlink(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	// Dangling NOW but the tail rejoin still sees the target directory:
	// link → real/missing means /t/link/f and /t/real/missing/f are the
	// same would-be object.
	if err := os.Symlink("real/missing", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	prov, err := NewLocal(map[string]string{"t": root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := prov.CanonicalPath(ctx, "/t/link/f")
	b := prov.CanonicalPath(ctx, "/t/real/missing/f")
	if a != b {
		t.Errorf("dangling-inside chain keys diverge: %q vs %q", a, b)
	}
}

func TestLocalCanonicalKeysSymlinkLoopDegradesLexically(t *testing.T) {
	root := t.TempDir()
	os.Symlink("loop-b", filepath.Join(root, "loop-a"))
	os.Symlink("loop-a", filepath.Join(root, "loop-b"))
	prov, err := NewLocal(map[string]string{"t": root})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Unresolvable — degradation must be deterministic and distinct, and
	// it must never collide with a real key.
	loopKey := prov.CanonicalPath(ctx, "/t/loop-a/f")
	if loopKey == prov.CanonicalPath(ctx, "/t/f") {
		t.Error("loop spelling squats on a real key")
	}
	if loopKey != prov.CanonicalPath(ctx, "/t/loop-a/f") {
		t.Error("loop key not deterministic")
	}
}

func TestSFTPCanonicalKeysResolveSymlinkAliasing(t *testing.T) {
	p, root := sftpFixture(t)
	// The fixture server runs against host-absolute spellings, so keys
	// are host-canonical — exactly what realpath truth means over wire.
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "sublink")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	direct := p.CanonicalPath(ctx, filepath.Join(root, "sub", "inner.txt"))
	aliased := p.CanonicalPath(ctx, filepath.Join(root, "sublink", "inner.txt"))
	if direct != aliased {
		t.Errorf("sftp aliased spellings key differently: %q vs %q — wire realpath not in effect", direct, aliased)
	}
}

func TestSFTPCanonicalKeysNonexistentTail(t *testing.T) {
	p, root := sftpFixture(t)
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "sublink")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	direct := p.CanonicalPath(ctx, filepath.Join(root, "sub", "newfile.txt"))
	aliased := p.CanonicalPath(ctx, filepath.Join(root, "sublink", "newfile.txt"))
	if direct != aliased {
		t.Errorf("sftp nonexistent-tail aliasing invisible: %q vs %q", direct, aliased)
	}
}

// TestEngineDedupeCatchesSymlinkAliasedTargets — the residual's core
// corruption shape, proven closed: two concurrent uploads whose bytes
// flow to one object through different spellings must not both hold
// live rows. Before resolution-aware keys the lexical scheme keyed
// them apart and both rows went live, splitting writes to one inode.
func TestEngineDedupeCatchesSymlinkAliasedTargets(t *testing.T) {
	fx := newEngineFixture(t)
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Join(fx.root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(fx.root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.engine.CreateUpload(ctx, "up1", "local", "/proj/real/blob.bin", 8, "tester"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.engine.CreateUpload(ctx, "up2", "local", "/proj/link/blob.bin", 8, "tester"); err == nil {
		t.Fatal("aliased second upload created a live row — the corruption direction is open")
	}
	// The same object through the NON-aliased spelling of a genuinely
	// different file must still dedupe independently: no false merge.
	if _, err := fx.engine.CreateUpload(ctx, "up3", "local", "/proj/real/other.bin", 8, "tester"); err != nil {
		t.Fatalf("independent target refused: %v", err)
	}
}
