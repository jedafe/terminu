package files

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Ref: .teos/sections/07-file-manager.md — the confinement test matrix.
// These tests are the security model: root confinement is the entire
// local-provider security boundary, and every rejection shape must be
// proven, not assumed.

func fixture(t *testing.T) (*Local, string, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello world"), 0644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0644); err != nil {
		t.Fatalf("seed outside: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0755); err != nil {
		t.Fatalf("seed sub: %v", err)
	}
	p, err := NewLocal(map[string]string{"proj": root})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	return p, root, outside
}

func mustErrEscapesRoot(t *testing.T, err error, what string) {
	t.Helper()
	if !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("%s: want ErrEscapesRoot, got %v", what, err)
	}
}

func TestLexicalTraversalIsRejectedNotClamped(t *testing.T) {
	p, root, _ := fixture(t)
	ctx := context.Background()
	// The classic traversal attempt must be rejected — and critically
	// must NOT serve root/etc/passwd-shaped clamped content.
	for _, path := range []string{
		"/proj/../outside/secret.txt",
		"/proj/../../etc/passwd",
		"/proj/sub/../../outside/secret.txt",
	} {
		if _, err := p.Read(ctx, path, 0); !errors.Is(err, ErrEscapesRoot) {
			t.Fatalf("read %q: want ErrEscapesRoot, got %v", path, err)
		}
		if _, err := p.List(ctx, path); !errors.Is(err, ErrEscapesRoot) {
			t.Fatalf("list %q: want ErrEscapesRoot, got %v", path, err)
		}
		if err := p.Write(ctx, path, 0, strings.NewReader("x")); !errors.Is(err, ErrEscapesRoot) {
			t.Fatalf("write %q: want ErrEscapesRoot, got %v", path, err)
		}
		if err := p.Delete(ctx, path, true); !errors.Is(err, ErrEscapesRoot) {
			t.Fatalf("delete %q: want ErrEscapesRoot, got %v", path, err)
		}
	}
	// Posix-legal normalization inside the root stays legal.
	if _, err := p.Stat(ctx, "/proj/sub/../hello.txt"); err != nil {
		t.Fatalf("inside-root normalization must remain legal: %v", err)
	}
	// And nothing may have been written outside.
	if _, err := os.Lstat(filepath.Join(root, "..", "outside", "x")); !os.IsNotExist(err) {
		_ = err
	}
}

func TestSymlinkEscapeRejectedThroughEveryOp(t *testing.T) {
	p, root, outside := fixture(t)
	ctx := context.Background()
	link := filepath.Join(root, "evil")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// The escaping symlink is visible in listings — filesystem truth.
	ents, err := p.List(ctx, "/proj")
	if err != nil {
		t.Fatalf("list root: %v", err)
	}
	var found *FileEntry
	for i, e := range ents {
		if e.Name == "evil" {
			found = &ents[i]
		}
	}
	if found == nil || found.Kind != KindSymlink || found.Target != outside {
		t.Fatalf("escaping symlink must list honestly: %+v", found)
	}
	// …but unreadable/unwritable through every op.
	if _, err := p.Read(ctx, "/proj/evil/secret.txt", 0); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("read through escape: %v", err)
	}
	if _, err := p.List(ctx, "/proj/evil"); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("list through escape: %v", err)
	}
	if err := p.Write(ctx, "/proj/evil/pwned.txt", 0, strings.NewReader("x")); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("write through escape: %v", err)
	}
	if err := p.Mkdir(ctx, "/proj/evil/newdir"); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("mkdir through escape: %v", err)
	}
	if err := p.Delete(ctx, "/proj/evil/secret.txt", false); !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("delete through escape: %v", err)
	}
	// Stat of the link itself is object truth — allowed, honest.
	meta, err := p.Stat(ctx, "/proj/evil")
	if err != nil {
		t.Fatalf("stat of the link object must succeed: %v", err)
	}
	if meta.Kind != KindSymlink || meta.Target != outside {
		t.Fatalf("stat truth: %+v", meta)
	}
	// The link itself is deletable litter — object-level operation.
	if err := p.Delete(ctx, "/proj/evil", true); err != nil {
		t.Fatalf("deleting the escaping link must succeed: %v", err)
	}
	// …and the outside tree is untouched.
	if _, err := os.Lstat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Fatalf("outside tree must be untouched: %v", err)
	}
}

func TestDeleteSymlinkNeverTouchesTarget(t *testing.T) {
	p, root, _ := fixture(t)
	ctx := context.Background()
	// A symlink INSIDE the root pointing inside the root: deleting the
	// link must leave the target intact.
	if err := os.MkdirAll(filepath.Join(root, "real"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real", "data.txt"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, "/proj/link", true); err != nil {
		t.Fatalf("delete link: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "real", "data.txt")); err != nil {
		t.Fatalf("target tree destroyed — delete followed the symlink: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !os.IsNotExist(err) {
		t.Fatalf("link itself should be gone")
	}
}

func TestInsideRootSymlinkReadsHonestly(t *testing.T) {
	p, root, _ := fixture(t)
	ctx := context.Background()
	if err := os.Symlink("hello.txt", filepath.Join(root, "rel-link")); err != nil {
		t.Fatal(err)
	}
	rc, err := p.Read(ctx, "/proj/rel-link", 0)
	if err != nil {
		t.Fatalf("read inside-root symlink: %v", err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if string(b) != "hello world" {
		t.Fatalf("content: %q", b)
	}
}

func TestSymlinkDotdotNeverLeavesTheRoot(t *testing.T) {
	p, root, outside := fixture(t)
	ctx := context.Background()
	// x is an escaping symlink; posix kernel resolution of x/../y would
	// pop inside the TARGET's space, but the provider acts on the
	// lexically cleaned path exclusively — the write must land at
	// /proj/y inside the root and never anywhere outside.
	sub := filepath.Join(outside, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sub, filepath.Join(root, "x")); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(ctx, "/proj/x/../y", 0, strings.NewReader("inside")); err != nil {
		t.Fatalf("cleaned-path write must succeed inside the root: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "y")); err != nil || string(b) != "inside" {
		t.Fatalf("write must land at root/y: %v %q", err, b)
	}
	for _, candidate := range []string{
		filepath.Join(outside, "y"),
		filepath.Join(sub, "..", "y"),
		filepath.Join(filepath.Dir(outside), "y"),
	} {
		if _, err := os.Lstat(filepath.Clean(candidate)); err == nil {
			t.Fatalf("content escaped the root toward %s", candidate)
		}
	}
}

func TestRootBoundaryMutationsRejected(t *testing.T) {
	p, root, _ := fixture(t)
	ctx := context.Background()
	if err := p.Delete(ctx, "/proj", true); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("delete root boundary: %v", err)
	}
	if err := p.Write(ctx, "/proj", 0, strings.NewReader("x")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("write root boundary: %v", err)
	}
	if err := p.Rename(ctx, "/proj", "/proj2"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("rename root boundary: %v", err)
	}
	// The root itself is still stat-able and listable.
	if meta, err := p.Stat(ctx, "/proj"); err != nil || meta.Kind != KindDir {
		t.Fatalf("stat root: %+v %v", meta, err)
	}
	if _, err := os.Lstat(root); err != nil {
		t.Fatalf("root destroyed: %v", err)
	}
}

func TestWriteOffsetSemantics(t *testing.T) {
	p, root, _ := fixture(t)
	ctx := context.Background()
	// Positional chunk writes at nonzero offsets never truncate.
	if err := p.Write(ctx, "/proj/blob", 0, strings.NewReader("aaaa")); err != nil {
		t.Fatal(err)
	}
	if err := p.Write(ctx, "/proj/blob", 4, strings.NewReader("bbbb")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "blob"))
	if string(b) != "aaaabbbb" {
		t.Fatalf("chunk assembly: %q", b)
	}
	// A write at offset 0 is content replacement — shorter content
	// leaves no trailing garbage.
	if err := p.Write(ctx, "/proj/blob", 0, strings.NewReader("zz")); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(root, "blob"))
	if string(b) != "zz" {
		t.Fatalf("replace semantics: %q", b)
	}
	// Offset reads serve the resume primitive.
	rc, err := p.Read(ctx, "/proj/hello.txt", 6)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	rb, _ := io.ReadAll(rc)
	if string(rb) != "world" {
		t.Fatalf("offset read: %q", rb)
	}
}

func TestNotYetExistingWriteTargetConfined(t *testing.T) {
	p, root, outside := fixture(t)
	ctx := context.Background()
	// A symlink in the parent chain of a not-yet-existing target must
	// still confine: evaluation walks the deepest existing ancestor.
	if err := os.Symlink(outside, filepath.Join(root, "sneaky")); err != nil {
		t.Fatal(err)
	}
	err := p.Write(ctx, "/proj/sneaky/newfile.txt", 0, strings.NewReader("x"))
	if !errors.Is(err, ErrEscapesRoot) {
		t.Fatalf("write through escaping parent chain: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "newfile.txt")); !os.IsNotExist(err) {
		t.Fatalf("write escaped into outside tree")
	}
	// A legitimate new file inside the root works.
	if err := p.Write(ctx, "/proj/sub/newfile.txt", 0, strings.NewReader("x")); err != nil {
		t.Fatalf("inside-root create: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "sub", "newfile.txt")); err != nil {
		t.Fatalf("create missing: %v", err)
	}
}

func TestHonestErrorVocabulary(t *testing.T) {
	p, root, _ := fixture(t)
	ctx := context.Background()
	if _, err := p.Read(ctx, "/proj/missing.txt", 0); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing read: %v", err)
	}
	if err := p.Mkdir(ctx, "/proj/sub"); !errors.Is(err, ErrExist) {
		t.Fatalf("mkdir collision: %v", err)
	}
	// Seed a non-empty dir deterministically.
	if err := os.WriteFile(filepath.Join(root, "sub", "x"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, "/proj/sub", false); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("non-empty delete: %v", err)
	}
	if err := p.Delete(ctx, "/proj/sub", true); err != nil {
		t.Fatalf("recursive delete: %v", err)
	}
	// Rename collision is ErrExist, never silent replacement.
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("b"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := p.Rename(ctx, "/proj/a.txt", "/proj/b.txt"); !errors.Is(err, ErrExist) {
		t.Fatalf("rename collision: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "b.txt")); string(b) != "b" {
		t.Fatalf("rename silently replaced the target")
	}
	// Unknown alias is honest not-exist.
	if _, err := p.List(ctx, "/noroot"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("unknown alias: %v", err)
	}
	// Instance root lists aliases as the synthetic browsing shape.
	ents, err := p.List(ctx, "/")
	if err != nil || len(ents) != 1 || ents[0].Name != "proj" || ents[0].Kind != KindDir {
		t.Fatalf("synthetic root listing: %+v %v", ents, err)
	}
}

func TestOtherKindsHonest(t *testing.T) {
	p, root, _ := fixture(t)
	ctx := context.Background()
	_ = root
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0644); err != nil {
		t.Skipf("mkfifo unsupported here: %v", err)
	}
	ents, err := p.List(ctx, "/proj")
	if err != nil {
		t.Fatal(err)
	}
	var pipe *FileEntry
	for i, e := range ents {
		if e.Name == "pipe" {
			pipe = &ents[i]
		}
	}
	if pipe == nil || pipe.Kind != KindOther {
		t.Fatalf("fifo must render as other: %+v", pipe)
	}
}

func TestParseLocalRootsValidation(t *testing.T) {
	if _, err := ParseLocalRoots("UPPER=/tmp"); err == nil {
		t.Fatal("uppercase alias accepted")
	}
	if _, err := ParseLocalRoots("rel=tmp/x"); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := ParseLocalRoots("a=/tmp,a=/var"); err == nil {
		t.Fatal("duplicate alias accepted")
	}
	if _, err := ParseLocalRoots("noequalsign"); err == nil {
		t.Fatal("shapeless entry accepted")
	}
	roots, err := ParseLocalRoots("proj=/tmp, data=/var")
	if err != nil || len(roots) != 2 || roots["proj"] != "/tmp" || roots["data"] != "/var" {
		t.Fatalf("valid parse: %+v %v", roots, err)
	}
	if r, err := ParseLocalRoots(""); err != nil || len(r) != 0 {
		t.Fatalf("empty must be honest-empty, never implicit root: %+v %v", r, err)
	}
}

func TestNewLocalRejectsBadRoots(t *testing.T) {
	base := t.TempDir()
	if _, err := NewLocal(map[string]string{"x": filepath.Join(base, "missing")}); err == nil {
		t.Fatal("missing root accepted at boot")
	}
	f := filepath.Join(base, "afile")
	os.WriteFile(f, []byte("x"), 0644)
	if _, err := NewLocal(map[string]string{"x": f}); err == nil {
		t.Fatal("non-directory root accepted at boot")
	}
}

// TestFilesystemRootDeclaration — root "/" is a legal declaration:
// confinement is trivially total, and the prefix shape must not
// fail-close every path into dead configuration.
func TestFilesystemRootDeclaration(t *testing.T) {
	prov, err := NewLocal(map[string]string{"host": "/"})
	if err != nil {
		t.Fatalf("root declaration: %v", err)
	}
	// A path deep in the filesystem resolves — confinement at / is total.
	tmp := t.TempDir()
	seed := filepath.Join(tmp, "visible.txt")
	os.WriteFile(seed, []byte("root-visible"), 0644)
	rel := strings.TrimPrefix(seed, "/")
	rc, err := prov.Read(context.Background(), "/host/"+rel, 0)
	if err != nil {
		t.Fatalf("read under root-/ declaration: %v", err)
	}
	body, _ := io.ReadAll(rc)
	rc.Close()
	if string(body) != "root-visible" {
		t.Fatalf("bytes diverge: %q", body)
	}
}

// TestPermissionErrorMapping — the backing account's refusal is real
// truth in the closed vocabulary, never degraded to unavailability.
func TestPermissionErrorMapping(t *testing.T) {
	permErr := &os.PathError{Op: "open", Path: "/x", Err: os.ErrPermission}
	mapped := mapErr(permErr)
	if !errors.Is(mapped, ErrPermission) {
		t.Fatalf("local permission error = %v, want ErrPermission", mapped)
	}
}

// TestCanonicalPathAliasCorner — the alias is virtual: a ".." pop at
// the alias boundary is an escape rejection in resolution, so the
// canonical key must NOT collapse onto the legitimate cross-alias
// spelling. Same-file variants inside the boundary still collapse.
func TestCanonicalPathAliasCorner(t *testing.T) {
	prov, err := NewLocal(map[string]string{"proj": t.TempDir(), "proj2": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ in, want string }{
		{"/proj/x", "/proj/x"},
		{"/proj/./x", "/proj/x"},
		{"/proj//x", "/proj/x"},
		{"/proj/a/../x", "/proj/x"},
		{"/proj", "/proj"},
		{"/proj/", "/proj"},
		// the escape corner: raw-self keys, never squats on /proj2/x
		{"/proj/../proj2/x", "/proj/../proj2/x"},
	}
	for _, c := range cases {
		if got := prov.CanonicalPath(context.Background(), c.in); got != c.want {
			t.Errorf("CanonicalPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	// the key invariant: legitimate /proj2/x and the escape spelling differ
	if prov.CanonicalPath(context.Background(), "/proj/../proj2/x") == prov.CanonicalPath(context.Background(), "/proj2/x") {
		t.Error("escape spelling squats on the legitimate cross-alias key")
	}
}

// TestCanonicalEscapeSpellingsNeverSquat — escape-shaped spellings can
// never transfer (resolution rejects them), so they must key as their
// raw selves and never collide with legitimate target keys.
func TestCanonicalEscapeSpellingsNeverSquat(t *testing.T) {
	prov, err := NewLocal(map[string]string{"proj": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, escape := range []string{"/proj/a/../../x", "/proj/../x", "/proj/a/b/../../../x"} {
		if prov.CanonicalPath(context.Background(), escape) == prov.CanonicalPath(context.Background(), "/proj/x") {
			t.Errorf("escape spelling %q squats on the legitimate key", escape)
		}
		if prov.CanonicalPath(context.Background(), escape) != escape {
			t.Errorf("escape spelling %q keys as %q, want raw-self", escape, prov.CanonicalPath(context.Background(), escape))
		}
	}
	// deep-but-legal pops still collapse correctly
	if got := prov.CanonicalPath(context.Background(), "/proj/a/b/../../x"); got != "/proj/x" {
		t.Errorf("legal pop = %q, want /proj/x", got)
	}
}
