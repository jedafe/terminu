// Ref: .teos/sections/07-file-manager.md — the StorageProvider contract.
// Providers are pure I/O: no audit, no policy — the server layer owns
// both. A provider never fabricates success and never swallows a partial
// write silently. off is the resume primitive: Read and Write are
// offset-based from the start, and a provider never emulates offsets it
// cannot honor.
package files

import (
	"context"
	"io"
	"path"
	"time"
)

// pathCleanPOSIX cleans at package scope, where no method-signature
// path parameter shadows the package name. Both posix-shaped providers
// share it as their canonicalization truth.
func pathCleanPOSIX(p string) string { return path.Clean(p) }

// Entry kinds — the closed vocabulary. `other` is the honest kind for
// anything that is not a regular file, directory, or symlink (sockets,
// devices, fifos): the UI renders those non-actionable rather than
// guessing.
const (
	KindFile    = "file"
	KindDir     = "dir"
	KindSymlink = "symlink"
	KindOther   = "other"
)

// ListSoftCap bounds one listing response. Directory enumeration is
// memory the deployment spends per read-tier request, and an unbounded
// listing is a resource-exhaustion shape any viewer can invoke. Providers
// return at most ListSoftCap+1 entries — the plus-one is the server's
// truncation-detection truth, never a silent exact fit. The constant is
// a cost-model value, not a behavioral knob (same class as the download
// progress stride): generous for any directory a human browses, fatal to
// the exhaustion shape.
const ListSoftCap = 10000

type StorageProvider interface {
	// List enumerates immediate children, bounded at ListSoftCap+1
	// entries. Implementations stop enumerating at the bound rather than
	// materializing unbounded directory truth; the server truncates the
	// plus-one and reports honest truncation to the client.
	List(ctx context.Context, path string) ([]FileEntry, error)
	Stat(ctx context.Context, path string) (FileMeta, error)
	Read(ctx context.Context, path string, off int64) (io.ReadCloser, error)
	Write(ctx context.Context, path string, off int64, r io.Reader) error
	Mkdir(ctx context.Context, path string) error
	Rename(ctx context.Context, from, to string) error
	Delete(ctx context.Context, path string, recursive bool) error
	// TransferPath is the operation-spelling truth for transfer rows:
	// the spelling provider operations will actually act on. It is NOT
	// the dedupe key. Remote posix semantics resolve ".." after symlink
	// substitution, so collapsing /a/c/../b to /a/b can route bytes to
	// a different file; sftp therefore preserves the caller's spelling.
	// Object keys are literal and answer identity. Local answers its
	// confined cleaned form because the local provider itself operates
	// on that form after resolution.
	TransferPath(path string) string
	// CanonicalPath is the resolution-aware dedupe-key truth. Keys are
	// semantic, not lexical: providers resolve symlinks as far as their
	// namespace honestly allows, so two spellings that would move the
	// same bytes share a key and the live-target invariant actually
	// catches them. Local evaluates the confined chain with host-
	// absolute semantics (the same machinery resolution enforces);
	// sftp asks the wire for canonicalization best-effort, walking up
	// to the deepest realpath-able ancestor for not-yet-existing
	// targets; object storage keys are literal — /a/./b is a genuinely
	// different object — so s3 answers identity. Every resolution
	// failure degrades to the lexical key: a spelling that cannot be
	// resolved cannot transfer either, so the degradation never hides
	// a live alias, it only declines to disprove one. The residual is
	// priced and documented: keys freeze the namespace at computation
	// time, and a symlink flipped between key computation and use is
	// visible to no keying scheme — confinement (never correctness of
	// bytes-in-flight) is what the kernel layer guarantees.
	CanonicalPath(ctx context.Context, path string) string
}

type FileEntry struct {
	Name    string    // base name, never a path
	Kind    string    // file | dir | symlink | other — closed vocabulary
	Size    int64     // bytes; -1 where unknowable without cost (s3 dirs)
	ModTime time.Time // zero where the provider cannot answer honestly
	Target  string    // symlink target when Kind=symlink, else empty
}

// FileMeta is the single-path answer shape — the same honesty fields as
// a listing entry minus the name (the caller knows what it asked for).
type FileMeta struct {
	Kind    string
	Size    int64
	ModTime time.Time
	Target  string
	// Identity is the provider's best opaque version evidence for the
	// object — inode/mtime truth locally, wire mtime+size over sftp, ETag
	// where object storage carries one. It is mutation evidence, never a
	// content hash or a durable cross-provider identity; transfer resume
	// compares it exactly and treats any difference as source change.
	Identity string
}

// FollowStatter is the optional capability posix-shaped providers expose
// for transfer byte truth: Stat remains object/lstat truth for the file
// manager, while transfer creation and verification need metadata for
// the object the read/write path would actually follow to.
type FollowStatter interface {
	StatFollow(ctx context.Context, path string) (FileMeta, error)
}

// statFollow resolves follow-terminal metadata where the provider knows
// the distinction, falling back to ordinary Stat for namespaces (object
// storage) where no symlink distinction exists.
func statFollow(ctx context.Context, prov StorageProvider, path string) (FileMeta, error) {
	if fs, ok := prov.(FollowStatter); ok {
		return fs.StatFollow(ctx, path)
	}
	return prov.Stat(ctx, path)
}
