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
	"time"
)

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

type StorageProvider interface {
	List(ctx context.Context, path string) ([]FileEntry, error)
	Stat(ctx context.Context, path string) (FileMeta, error)
	Read(ctx context.Context, path string, off int64) (io.ReadCloser, error)
	Write(ctx context.Context, path string, off int64, r io.Reader) error
	Mkdir(ctx context.Context, path string) error
	Rename(ctx context.Context, from, to string) error
	Delete(ctx context.Context, path string, recursive bool) error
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
}
