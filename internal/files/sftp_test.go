package files

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"

	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
)

// Ref: .teos/sections/07-file-manager.md — SFTP provider tests run the
// real protocol end-to-end: an in-process sftp server backed by a temp
// directory serves one end of a pipe, the provider's dial seam connects
// the other. Nothing is mocked — wire behavior cannot hide behind a
// shallow fake.

func sftpPipeProvider(t *testing.T, root string) *SFTP {
	t.Helper()
	dial := func(ctx context.Context) (*sftp.Client, error) {
		clientConn, proxyClientEnd := net.Pipe()
		proxyServerEnd, serverConn := net.Pipe()
		server, err := sftp.NewServer(serverConn)
		if err != nil {
			clientConn.Close()
			serverConn.Close()
			proxyClientEnd.Close()
			proxyServerEnd.Close()
			return nil, err
		}
		go server.Serve()
		// pkg/sftp's server answers realpath lexically — it is a
		// transport fixture, not a posix oracle. Real servers
		// canonicalize genuinely, and the dedupe-key tests depend on
		// that truth, so a frame proxy answers realpath with host
		// resolution while every other operation flows verbatim.
		go realpathProxy(proxyClientEnd, proxyServerEnd)
		t.Cleanup(func() { server.Close() })
		return sftp.NewClientPipe(clientConn, clientConn)
	}
	// Sanity: the fixture root must exist.
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		t.Fatalf("fixture root: %v", err)
	}
	return NewSFTP(dial)
}

func sftpFixture(t *testing.T) (*SFTP, string) {
	t.Helper()
	root := t.TempDir()
	seed := map[string]string{
		"hello.txt":     "hello world",
		"sub/inner.txt": "inner",
	}
	for rel, content := range seed {
		abs := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(abs), 0755)
		if err := os.WriteFile(abs, []byte(content), 0644); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return sftpPipeProvider(t, root), root
}

func TestSFTPListAndKinds(t *testing.T) {
	p, root := sftpFixture(t)
	ctx := context.Background()
	if err := os.Symlink(filepath.Join(root, "hello.txt"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	ents, err := p.List(ctx, root)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var file, dir, link int
	for _, e := range ents {
		switch {
		case e.Name == "hello.txt" && e.Kind == KindFile:
			file++
		case e.Name == "sub" && e.Kind == KindDir:
			dir++
		case e.Name == "link" && e.Kind == KindSymlink:
			link++
			if e.Target != filepath.Join(root, "hello.txt") {
				t.Fatalf("symlink target must be honest data: %q", e.Target)
			}
		}
	}
	if file != 1 || dir != 1 || link != 1 {
		t.Fatalf("kinds: %+v", ents)
	}
}

func TestSFTPReadOffsetAndContent(t *testing.T) {
	p, root := sftpFixture(t)
	ctx := context.Background()
	rc, err := p.Read(ctx, filepath.Join(root, "hello.txt"), 6)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "world" {
		t.Fatalf("offset content: %q", b)
	}
	// Full close twice must not panic — client/file pair closes once.
	rc, err = p.Read(ctx, filepath.Join(root, "hello.txt"), 0)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(rc)
	if err := rc.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := p.Read(ctx, filepath.Join(root, "missing.txt"), 0); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing read: %v", err)
	}
	if _, err := p.Read(ctx, filepath.Join(root, "sub"), 0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("directory read: %v", err)
	}
}

func TestSFTPWritePositional(t *testing.T) {
	p, root := sftpFixture(t)
	ctx := context.Background()
	target := filepath.Join(root, "blob")
	if err := p.Write(ctx, target, 0, strings.NewReader("aaaa")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := p.Write(ctx, target, 4, strings.NewReader("bbbb")); err != nil {
		t.Fatalf("append write: %v", err)
	}
	b, _ := os.ReadFile(target)
	if string(b) != "aaaabbbb" {
		t.Fatalf("positional assembly: %q", b)
	}
	// Replace-at-zero truncates.
	if err := p.Write(ctx, target, 0, strings.NewReader("zz")); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(target)
	if string(b) != "zz" {
		t.Fatalf("replace semantics: %q", b)
	}
}

func TestSFTPStatObjectTruth(t *testing.T) {
	p, root := sftpFixture(t)
	ctx := context.Background()
	if err := os.Symlink(filepath.Join(root, "hello.txt"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	meta, err := p.Stat(ctx, filepath.Join(root, "link"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if meta.Kind != KindSymlink || meta.Target != filepath.Join(root, "hello.txt") {
		t.Fatalf("object truth: %+v", meta)
	}
	meta, err = p.Stat(ctx, filepath.Join(root, "hello.txt"))
	if err != nil || meta.Kind != KindFile || meta.Size != 11 {
		t.Fatalf("file stat: %+v %v", meta, err)
	}
	if _, err := p.Stat(ctx, filepath.Join(root, "missing")); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing stat: %v", err)
	}
}

func TestSFTPMkdirRenameDelete(t *testing.T) {
	p, root := sftpFixture(t)
	ctx := context.Background()
	if err := p.Mkdir(ctx, filepath.Join(root, "newdir")); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := p.Mkdir(ctx, filepath.Join(root, "newdir")); !errors.Is(err, ErrExist) {
		t.Fatalf("mkdir collision: %v", err)
	}
	// Rename happy path.
	if err := p.Rename(ctx, filepath.Join(root, "hello.txt"), filepath.Join(root, "renamed.txt")); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("source survived rename")
	}
	// Collision never replaces.
	if err := os.WriteFile(filepath.Join(root, "exists.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := p.Rename(ctx, filepath.Join(root, "renamed.txt"), filepath.Join(root, "exists.txt")); !errors.Is(err, ErrExist) {
		t.Fatalf("rename collision: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "exists.txt")); string(b) != "keep" {
		t.Fatalf("target silently replaced")
	}
	// Missing source.
	if err := p.Rename(ctx, filepath.Join(root, "missing"), filepath.Join(root, "z")); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing rename source: %v", err)
	}
	// Non-empty non-recursive delete.
	if err := p.Write(ctx, filepath.Join(root, "newdir", "x"), 0, strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, filepath.Join(root, "newdir"), false); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("not-empty: %v", err)
	}
	// Recursive delete cleans the tree.
	if err := p.Delete(ctx, filepath.Join(root, "newdir"), true); err != nil {
		t.Fatalf("recursive: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "newdir")); !os.IsNotExist(err) {
		t.Fatalf("tree survived recursive delete")
	}
	// Missing delete is honest absence.
	if err := p.Delete(ctx, filepath.Join(root, "newdir"), true); !errors.Is(err, ErrNotExist) {
		t.Fatalf("missing delete: %v", err)
	}
}

func TestSFTPRecursiveDeleteNeverFollowsSymlinks(t *testing.T) {
	p, root := sftpFixture(t)
	ctx := context.Background()
	// A tree containing a symlink to an outside dir: recursive delete
	// must remove the link object and leave the outside tree intact.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "precious.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(root, "tree")
	os.MkdirAll(tree, 0755)
	if err := os.Symlink(outside, filepath.Join(tree, "outlink")); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(ctx, tree, true); err != nil {
		t.Fatalf("recursive delete: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "precious.txt")); err != nil {
		t.Fatalf("delete followed the symlink into the outside tree: %v", err)
	}
}

// TestSFTPPermissionMapping — the wire carries permission truth
// (SSH_FX_PERMISSION_DENIED = 3); the translation must surface it as
// the account's own refusal, never as provider unavailability.
func TestSFTPPermissionMapping(t *testing.T) {
	mapped := mapSFTPError(&sftp.StatusError{Code: 3})
	if !errors.Is(mapped, ErrPermission) {
		t.Fatalf("wire permission error = %v, want ErrPermission", mapped)
	}
	// no-such-file keeps its own truth — the mapping is narrow
	missing := mapSFTPError(&sftp.StatusError{Code: 2})
	if !errors.Is(missing, ErrNotExist) {
		t.Fatalf("wire missing-file error = %v, want ErrNotExist", missing)
	}
}

// sftpEngineFixture wires the transfer engine against the pipe-served
// SFTP provider — the same matrix shape as the local engine fixture, but
// every byte crosses the real protocol.
func sftpEngineFixture(t *testing.T) (*Engine, *gen.Queries, string) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	prov := sftpPipeProvider(t, root)
	d, err := db.Open(context.Background(), filepath.Join(base, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	q := gen.New(d)
	resolve := func(ctx context.Context, instance string) (StorageProvider, error) {
		return prov, nil
	}
	eng := NewEngine(q, resolve, nil, EngineConfig{
		ChunkBytes: 1024, MaxInFlight: 2, StagingDir: filepath.Join(base, "staging"),
	})
	return eng, q, root
}

// TestSFTPTransferPathPreservesDotDotSemantics — the review's routing
// defect. Remote posix resolves ".." AFTER symlink substitution: when
// a/c is a symlink into x/y, the spelling a/c/../b names x/b, NOT a/b.
// Lexically rewriting the operation path routes bytes to the wrong file.
// The transfer row must carry the caller's exact spelling and the bytes
// must land where kernel semantics put them.
func TestSFTPTransferPathPreservesDotDotSemantics(t *testing.T) {
	eng, _, root := sftpEngineFixture(t)
	ctx := context.Background()

	// Layout: x/y is a real directory; a/c symlinks to it. Kernel truth:
	// a/c/../b pops inside the symlink TARGET — x/b.
	os.MkdirAll(filepath.Join(root, "x", "y"), 0755)
	os.MkdirAll(filepath.Join(root, "a"), 0755)
	if err := os.Symlink(filepath.Join(root, "x", "y"), filepath.Join(root, "a", "c")); err != nil {
		t.Fatal(err)
	}

	// The spelling must be concatenated, never Joined — Join would clean
	// away the very semantics under test.
	spelling := root + "/a/c/../b"
	row, err := eng.CreateUpload(ctx, "t1", "sftp", spelling, 4, "tester")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if row.Path != spelling {
		t.Fatalf("operation spelling rewritten: %q — the routing defect is back", row.Path)
	}
	want := root + "/a/b"
	if row.KeyPath != want {
		t.Fatalf("dedupe key = %q, want lexically-cleaned %q", row.KeyPath, want)
	}

	if _, err := eng.AdmitChunk(ctx, "t1", 0, strings.NewReader("data")); err != nil {
		t.Fatalf("admit: %v", err)
	}
	// Bytes must land at x/b — the kernel-semantic resolution — never
	// at the lexically collapsed a/b.
	if got, err := os.ReadFile(filepath.Join(root, "x", "b")); err != nil || string(got) != "data" {
		t.Fatalf("kernel-semantic target wrong: %q %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "a", "b")); !os.IsNotExist(err) {
		t.Fatal("bytes materialized at the lexically collapsed path — remote posix semantics violated")
	}
}

// TestSFTPDotDotDedupeIsConservative — the two spellings a/c/../b and
// a/b CAN be distinct files under symlink semantics, yet they share one
// dedupe key. That direction is deliberate: a false conflict is a safe
// refusal, while a missed alias is the corruption direction. The test
// pins the conservative refusal so a future "smarter" key cannot quietly
// reintroduce the aliasing hole.
func TestSFTPDotDotDedupeIsConservative(t *testing.T) {
	eng, _, root := sftpEngineFixture(t)
	ctx := context.Background()
	os.MkdirAll(filepath.Join(root, "x", "y"), 0755)
	os.MkdirAll(filepath.Join(root, "a"), 0755)
	if err := os.Symlink(filepath.Join(root, "x", "y"), filepath.Join(root, "a", "c")); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.CreateUpload(ctx, "t1", "sftp", root+"/a/c/../b", 4, "tester"); err != nil {
		t.Fatal(err)
	}
	// The plain spelling keys identically even though symlink semantics
	// would route it elsewhere — refusal, never concurrent interleaving.
	if _, err := eng.CreateUpload(ctx, "t2", "sftp", root+"/a/b", 4, "tester"); err == nil {
		t.Fatal("conservative dedupe must refuse the second live target")
	}
}

// TestSFTPStatFollowResolvesTerminalSymlink — transfer metadata truth:
// Stat remains lstat-shaped object truth for the file manager while
// StatFollow answers for the object reads/writes actually reach.
func TestSFTPStatFollowResolvesTerminalSymlink(t *testing.T) {
	p, root := sftpFixture(t)
	ctx := context.Background()
	if err := os.Symlink(filepath.Join(root, "hello.txt"), filepath.Join(root, "follow-me")); err != nil {
		t.Fatal(err)
	}
	obj, err := p.Stat(ctx, filepath.Join(root, "follow-me"))
	if err != nil {
		t.Fatal(err)
	}
	if obj.Kind != KindSymlink {
		t.Fatalf("Stat must remain object truth: %s", obj.Kind)
	}
	followed, err := p.StatFollow(ctx, filepath.Join(root, "follow-me"))
	if err != nil {
		t.Fatalf("StatFollow: %v", err)
	}
	if followed.Kind != KindFile || followed.Size != int64(len("hello world")) {
		t.Fatalf("StatFollow must answer for the target: %+v", followed)
	}
	if followed.Identity == "" {
		t.Fatal("wire metadata must carry mutation evidence")
	}
}
