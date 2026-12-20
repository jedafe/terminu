package files

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Dangling symlinks are still symlinks. "The target does not exist yet" is
// precisely the write-creation shape, so confinement must resolve the link
// target rather than treating failed full-path evaluation as absence.
func TestDanglingSymlinkEscapeRejected(t *testing.T) {
	p, root, outside := fixture(t)
	ctx := context.Background()

	cases := []struct {
		name   string
		link   string
		target string
		path   string
	}{
		{
			name:   "terminal absolute",
			link:   filepath.Join(root, "dangle-abs"),
			target: filepath.Join(outside, "missing-victim"),
			path:   "/proj/dangle-abs",
		},
		{
			name:   "terminal relative",
			link:   filepath.Join(root, "dangle-rel"),
			target: "../outside/missing-relative",
			path:   "/proj/dangle-rel",
		},
		{
			name:   "intermediate dangling",
			link:   filepath.Join(root, "dangle-dir"),
			target: filepath.Join(outside, "missing-dir"),
			path:   "/proj/dangle-dir/sub/file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Symlink(tc.target, tc.link); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			if err := p.Write(ctx, tc.path, 0, strings.NewReader("escape")); !errors.Is(err, ErrEscapesRoot) {
				t.Fatalf("write through dangling escape = %v, want ErrEscapesRoot", err)
			}
			if _, err := os.Lstat(filepath.Join(outside, "missing-victim")); !os.IsNotExist(err) {
				t.Fatalf("absolute dangling target was created outside: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(outside, "missing-relative")); !os.IsNotExist(err) {
				t.Fatalf("relative dangling target was created outside: %v", err)
			}
			if _, err := p.Read(ctx, tc.path, 0); !errors.Is(err, ErrEscapesRoot) {
				t.Fatalf("read through dangling escape = %v, want ErrEscapesRoot", err)
			}
			if err := os.Remove(tc.link); err != nil {
				t.Fatalf("cleanup link: %v", err)
			}
		})
	}
}

func TestDanglingSymlinkChainEscapeRejected(t *testing.T) {
	p, root, outside := fixture(t)
	final := filepath.Join(outside, "chain-victim")
	first := filepath.Join(root, "chain-final")
	second := filepath.Join(root, "chain-entry")
	if err := os.Symlink(final, first); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(first, second); err != nil {
		t.Fatal(err)
	}
	err := p.Write(context.Background(), "/proj/chain-entry", 0, strings.NewReader("escape"))
	if !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("write through dangling chain = %v, want ErrEscapesRoot", err)
	}
	if _, statErr := os.Lstat(final); !os.IsNotExist(statErr) {
		t.Fatalf("chain target created outside: %v", statErr)
	}
}

func TestDanglingSymlinkInsideRootMayCreateInsideTarget(t *testing.T) {
	p, root, _ := fixture(t)
	target := filepath.Join(root, "new-inside-target")
	link := filepath.Join(root, "inside-dangle")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(context.Background(), "/proj/inside-dangle", 0, strings.NewReader("inside")); err != nil {
		t.Fatalf("inside-root dangling target must remain writable: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "inside" {
		t.Fatalf("inside target bytes = %q err=%v", got, err)
	}
}

func TestNewLocalRejectsOverlappingRoots(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	nested := filepath.Join(root, "nested")
	other := filepath.Join(base, "other")
	for _, d := range []string{nested, other} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		roots map[string]string
	}{
		{"exact duplicate", map[string]string{"one": root, "two": root}},
		{"nested", map[string]string{"one": root, "two": nested}},
		{"parent reversed", map[string]string{"one": nested, "two": root}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewLocal(tc.roots); err == nil || !strings.Contains(err.Error(), "overlap") {
				t.Fatalf("overlapping roots accepted: %v", err)
			}
		})
	}

	// Evaluated overlap counts too: aliases that merely spell the same
	// directory differently would still give one inode two transfer keys.
	linkRoot := filepath.Join(base, "root-link")
	if err := os.Symlink(root, linkRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocal(map[string]string{"one": root, "two": linkRoot}); err == nil {
		t.Fatal("symlink-evaluated duplicate roots accepted")
	}

	// Disjoint roots remain legal.
	if _, err := NewLocal(map[string]string{"one": root, "two": other}); err != nil {
		t.Fatalf("disjoint roots rejected: %v", err)
	}
}

// TestListBoundedAtSoftCap — a directory larger than the listing cap
// enumerates at most cap+1 entries: the plus-one is the server's
// truncation evidence, and enumeration must stop rather than
// materializing unbounded directory truth for a read-tier request.
func TestListBoundedAtSoftCap(t *testing.T) {
	root := t.TempDir()
	big := filepath.Join(root, "big")
	if err := os.MkdirAll(big, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < ListSoftCap+2; i++ {
		if err := os.WriteFile(filepath.Join(big, fmt.Sprintf("f%05d", i)), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	prov, err := NewLocal(map[string]string{"proj": root})
	if err != nil {
		t.Fatal(err)
	}
	ents, err := prov.List(context.Background(), "/proj/big")
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != ListSoftCap+1 {
		t.Fatalf("listing returned %d entries, want exactly cap+1 = %d", len(ents), ListSoftCap+1)
	}

	// A small directory is unaffected — exactly the honest complete shape.
	small := filepath.Join(root, "small")
	os.MkdirAll(small, 0755)
	for i := 0; i < 3; i++ {
		os.WriteFile(filepath.Join(small, fmt.Sprintf("f%d", i)), nil, 0644)
	}
	ents, err = prov.List(context.Background(), "/proj/small")
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 3 {
		t.Fatalf("small listing = %d, want 3", len(ents))
	}
}

// The review's matrix demanded loops and every operation type, not only
// write/read. A symlink loop must never hang resolution (the depth bound
// degrades it to an honest error, matching the kernel's own ELOOP), and
// mkdir — the creation operation that is not a byte write — must refuse
// dangling escapes exactly as write does.
func TestDanglingSymlinkLoopAndMkdirMatrix(t *testing.T) {
	p, root, outside := fixture(t)
	ctx := context.Background()

	// Loop: a ↔ b. Resolution must terminate in an honest error rather
	// than hanging the request or overflowing the stack — the depth bound
	// is the server's version of the kernel's ELOOP.
	if err := os.Symlink("loop-b", filepath.Join(root, "loop-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("loop-a", filepath.Join(root, "loop-b")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- p.Write(ctx, "/proj/loop-a", 0, strings.NewReader("x"))
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("write through symlink loop must fail")
		}
	case <-ctx.Done():
		t.Fatal("unreachable")
	case <-time.After(5 * time.Second):
		t.Fatal("resolution hung on symlink loop — depth bound broken")
	}

	// mkdir through a dangling escape refuses exactly as write does, and
	// never creates the outside directory.
	link := filepath.Join(root, "mkdir-dangle")
	target := filepath.Join(outside, "missing-mkdir-victim")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := p.Mkdir(ctx, "/proj/mkdir-dangle"); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("mkdir through dangling escape = %v, want ErrEscapesRoot", err)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("mkdir created outside through dangling link: %v", err)
	}
	// And one level deeper: mkdir naming a child BELOW a dangling escape.
	if err := p.Mkdir(ctx, "/proj/mkdir-dangle/sub"); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("mkdir below dangling escape = %v, want ErrEscapesRoot", err)
	}
}
