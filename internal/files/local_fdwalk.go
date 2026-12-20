//go:build linux || darwin || freebsd || netbsd || openbsd

package files

// Ref: .teos/sections/07-file-manager.md — portable race-proof
// confinement. openat2's RESOLVE_BENEATH is Linux-only, but kernel-atomic
// single-path resolution is not what confinement fundamentally needs:
// component-wise fd-anchored walking closes the evaluation/use race on
// every posix platform. The proof shape: the root descriptor pins the
// root inode; each intermediate component is opened openat-relative to
// the pinned parent with O_NOFOLLOW, so a post-evaluation symlink swap
// fails honestly with ELOOP rather than redirecting; directory hard
// links do not exist on posix, so no real-object substitution can
// reference anything outside the root's own inode tree; and the fd
// anchor means post-open renames are irrelevant — the descriptor names
// the object, not the spelling. Escape requires a symlink (refused), a
// ".." component (rejected defensively — the evaluated spelling never
// carries one), or privileges the in-root attacker does not have
// (mounts, host root).
//
// This file compiles on Linux too — deliberately: the dev host is
// Linux, so the regression matrix exercises this layer behaviorally
// here, and Linux kernels older than 5.6 (no openat2) fall back to it
// instead of the racy evaluate-then-use path. The layer's one honest
// constraint versus openat2: posix has no O_PATH, so anchors are
// O_RDONLY — traversing a directory requires read permission on it.
// Inside an operator's own trees that is the ordinary shape; where it
// is not, the operation fails EACCES honestly rather than escaping.
//
// Windows and the non-enumerated platforms keep the documented
// evaluate-then-use fallback in local_fdops_other.go — absence of the
// openat family is a real platform fact, never a shim to hide.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// fdwalkDirFlags are the intermediate-component anchor shape: directory
// objects only, symlinks never followed — a swap-injected link is an
// honest ELOOP, not a redirect.
const fdwalkDirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// fdwalkOpenRoot pins the evaluated root portably. O_PATH is Linux-only,
// so the anchor is O_RDONLY: object-pinned identical in every way that
// matters for confinement, at the cost of needing read permission on
// the root itself — the operator's own declared root, where that is the
// ordinary shape.
func fdwalkOpenRoot(root string) (int, error) {
	return unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// withFdwalkRootFd is fdwalk's per-operation batch pin, mirroring
// withRootFd's lifecycle discipline exactly.
func withFdwalkRootFd(root string, fn func(rfd int) error) error {
	rfd, err := fdwalkOpenRoot(root)
	if err != nil {
		return mapErr(err)
	}
	defer unix.Close(rfd)
	return fn(rfd)
}

// fdwalkPin resolves the evaluated, symlink-free root-relative spelling
// component by component from rootfd and returns a descriptor to the
// object at rel, opened with leafFlags. Every component before the last
// is anchored as a directory with O_NOFOLLOW. The defensive component
// validation is the layer's own integrity: unlike openat2 there is no
// kernel BENEATH re-proof underneath this walk, so the spelling's
// invariants (relative, no "..") are enforced rather than assumed —
// evaluation guarantees them, and a guarantee enforced twice is the
// correct shape for a security boundary implemented in userspace.
func fdwalkPin(rootfd int, rel string, leafFlags int, mode uint32) (int, error) {
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") {
		return -1, fmt.Errorf("%w: fdwalk spelling %q is absolute", ErrEscapesRoot, rel)
	}
	if rel == "" {
		// resolve() never emits the empty spelling — the root is "." —
		// but a walk that opened nothing would alias the caller's rootfd
		// into the returned ownership. Normalize defensively.
		rel = "."
	}
	if filepath.Clean(rel) != rel {
		// A non-clean spelling would let redundant or pop components
		// reach the walk with meanings the evaluation layer already
		// decided. The evaluated forms are clean by construction; this
		// is enforcement of the invariant, not trust in it.
		return -1, fmt.Errorf("%w: fdwalk spelling %q is not clean", ErrEscapesRoot, rel)
	}
	cur := rootfd
	pinned := false
	defer func() {
		if !pinned && cur != rootfd {
			unix.Close(cur)
		}
	}()
	comps := strings.Split(rel, "/")
	for i, comp := range comps {
		if comp == "" {
			continue
		}
		if comp == ".." {
			return -1, fmt.Errorf("%w: fdwalk spelling %q carries a pop", ErrEscapesRoot, rel)
		}
		last := i == len(comps)-1
		flags := fdwalkDirFlags
		if last {
			flags = leafFlags
		}
		next, err := unix.Openat(cur, comp, flags, mode)
		if err != nil {
			return -1, err
		}
		if cur != rootfd {
			unix.Close(cur)
		}
		cur = next
	}
	pinned = true
	return cur, nil
}

// fdwalkPinParent anchors the parent chain for an object-level operation
// and returns the parent directory descriptor. The parent is always a
// directory, so the leaf opens with the same directory anchor shape as
// every intermediate.
func fdwalkPinParent(rootfd int, parentRel string) (int, error) {
	return fdwalkPin(rootfd, parentRel, fdwalkDirFlags, 0)
}

// fdFileInfo adapts stat truth to os.FileInfo — the single conversion
// shared by every confinement layer, since all of them produce the same
// syscall.Stat_t. Mtime field naming differs by platform (linux Mtim,
// darwin/BSD Mtimespec); the extraction lives in the platform files.
type fdFileInfo struct {
	name string
	st   unix.Stat_t
}

func (fi *fdFileInfo) Name() string { return fi.name }
func (fi *fdFileInfo) Size() int64  { return fi.st.Size }
func (fi *fdFileInfo) Mode() os.FileMode {
	m := os.FileMode(fi.st.Mode & 0777)
	switch fi.st.Mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		m |= os.ModeDir
	case syscall.S_IFLNK:
		m |= os.ModeSymlink
	case syscall.S_IFCHR:
		m |= os.ModeCharDevice
	case syscall.S_IFBLK:
		m |= os.ModeDevice
	case syscall.S_IFIFO:
		m |= os.ModeNamedPipe
	case syscall.S_IFSOCK:
		m |= os.ModeSocket
	}
	return m
}
func (fi *fdFileInfo) IsDir() bool         { return fi.Mode().IsDir() }
func (fi *fdFileInfo) Sys() interface{}    { return &fi.st }
func (fi *fdFileInfo) nlink() uint64       { return uint64(fi.st.Nlink) }
func (fi *fdFileInfo) statT() *unix.Stat_t { return &fi.st }

func (fi *fdFileInfo) ModTime() time.Time { return statMtime(&fi.st) }

// errResolutionShifted is the honest verdict when the object at the
// evaluated spelling no longer matches what evaluation proved — a
// symlink appeared where resolution found none. Never an escape: the
// walk refused before following anything. The operator-facing truth is
// that the operation raced the namespace and must be re-evaluated,
// which a retry does naturally.
var errResolutionShifted = errors.New("object at evaluated spelling shifted after evaluation")

// fdwalkStatLeaf stats the terminal object without following it and
// refuses the symlink shape: chain-level operations consume fully
// evaluated spellings in which no component is a link in the stable
// state, so a terminal link at use time is post-evaluation injection —
// honest refusal, never silent following. followSelects whether the
// refusal applies (chain-level) or the object stat stands as-is
// (object-level, where the terminal link is the object of interest).
func fdwalkStatLeaf(parentfd int, base string, followSelects bool) (*fdFileInfo, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(parentfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if followSelects && st.Mode&syscall.S_IFMT == syscall.S_IFLNK {
		return nil, errResolutionShifted
	}
	return &fdFileInfo{name: base, st: st}, nil
}

func fdwalkStatObject(cp confinedPath) (os.FileInfo, error) {
	var info os.FileInfo
	err := withFdwalkRootFd(cp.root, func(rfd int) error {
		parentfd, err := fdwalkPinParent(rfd, cp.evalParentRel)
		if err != nil {
			return mapErr(err)
		}
		defer unix.Close(parentfd)
		fi, err := fdwalkStatLeaf(parentfd, cp.base, false)
		if err != nil {
			return mapErr(err)
		}
		info = fi
		return nil
	})
	return info, err
}

func fdwalkStatFollow(cp confinedPath) (os.FileInfo, error) {
	var info os.FileInfo
	err := withFdwalkRootFd(cp.root, func(rfd int) error {
		// evalRel is fully evaluated in the stable state, so object-level
		// truth here IS follow truth — with the terminal-link refusal as
		// the race honesty the kernel layer expresses as EXDEV.
		parentRel, base := splitParentBase(cp.evalRel)
		parentfd, err := fdwalkPinParent(rfd, parentRel)
		if err != nil {
			return mapErr(err)
		}
		defer unix.Close(parentfd)
		fi, err := fdwalkStatLeaf(parentfd, base, true)
		if err != nil {
			return mapErr(err)
		}
		fi.name = filepath.Base(cp.lexical)
		info = fi
		return nil
	})
	return info, err
}

func fdwalkOpenRead(cp confinedPath, off int64) (*os.File, error) {
	var file *os.File
	err := withFdwalkRootFd(cp.root, func(rfd int) error {
		fd, err := fdwalkPin(rfd, cp.evalRel, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return mapErr(err)
		}
		f := os.NewFile(uintptr(fd), cp.lexical)
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return mapErr(err)
		}
		if st.IsDir() {
			f.Close()
			return fmt.Errorf("%w: directory is not a byte stream", ErrUnsupported)
		}
		if _, err := f.Seek(off, 0); err != nil {
			f.Close()
			return err
		}
		file = f
		return nil
	})
	return file, err
}

func fdwalkOpenWrite(cp confinedPath, off int64) (*os.File, error) {
	var file *os.File
	err := withFdwalkRootFd(cp.root, func(rfd int) error {
		fd, err := fdwalkPin(rfd, cp.evalRel, unix.O_WRONLY|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0644)
		if err != nil {
			return mapErr(err)
		}
		file = os.NewFile(uintptr(fd), cp.lexical)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return gateHardlinkedWrite(file, off, cp.lexical)
}

func fdwalkOpenDir(cp confinedPath) (*os.File, error) {
	var file *os.File
	err := withFdwalkRootFd(cp.root, func(rfd int) error {
		fd, err := fdwalkPin(rfd, cp.evalRel, fdwalkDirFlags, 0)
		if err != nil {
			return mapErr(err)
		}
		file = os.NewFile(uintptr(fd), cp.lexical)
		return nil
	})
	return file, err
}

func fdwalkMkdir(cp confinedPath) error {
	return withFdwalkRootFd(cp.root, func(rfd int) error {
		parentRel, base := splitParentBase(cp.evalRel)
		parentfd, err := fdwalkPinParent(rfd, parentRel)
		if err != nil {
			return mapErr(err)
		}
		defer unix.Close(parentfd)
		return mapErr(unix.Mkdirat(parentfd, base, 0755))
	})
}

// fdwalkObjectExists probes the terminal object without following it —
// rename's never-replaces pre-check where the platform lacks an atomic
// no-replace primitive.
func fdwalkObjectExists(parentfd int, base string) (bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(parentfd, base, &st, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	return false, err
}

func fdwalkRename(cpFrom, cpTo confinedPath) error {
	return withFdwalkRootFd(cpFrom.root, func(rfdFrom int) error {
		return withFdwalkRootFd(cpTo.root, func(rfdTo int) error {
			oldParent, err := fdwalkPinParent(rfdFrom, cpFrom.evalParentRel)
			if err != nil {
				return mapErr(err)
			}
			defer unix.Close(oldParent)
			newParent, err := fdwalkPinParent(rfdTo, cpTo.evalParentRel)
			if err != nil {
				return mapErr(err)
			}
			defer unix.Close(newParent)
			return renameNoReplace(oldParent, cpFrom.base, newParent, cpTo.base)
		})
	})
}

func fdwalkDelete(cp confinedPath, recursive bool) error {
	return withFdwalkRootFd(cp.root, func(rfd int) error {
		parentfd, err := fdwalkPinParent(rfd, cp.evalParentRel)
		if err != nil {
			return mapErr(err)
		}
		defer unix.Close(parentfd)
		if recursive {
			return removeAllAtFd(parentfd, cp.base)
		}
		err = unix.Unlinkat(parentfd, cp.base, 0)
		if errors.Is(err, syscall.EISDIR) {
			err = unix.Unlinkat(parentfd, cp.base, unix.AT_REMOVEDIR)
		}
		return mapErr(err)
	})
}

// removeAllAtFd is the race-safe recursive delete, shared by every
// confinement layer: each descent step is a single-component openat
// with O_NOFOLLOW relative to an already-pinned parent, so no layer-
// specific enforcement is needed inside the recursion — confinement is
// inherited from whatever pinned the entry parent. Symlinks are deleted
// as the objects they are, never followed; directory hard links do not
// exist on posix, so cycles are impossible by construction. The entry
// object is probed with fstatat rather than open+fstat so the stat
// itself needs no read permission on the object.
func removeAllAtFd(parentfd int, base string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parentfd, base, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return mapErr(err)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return mapErr(unix.Unlinkat(parentfd, base, 0))
	}
	// A real directory — the nofollow stat above proved the object is
	// not a link. Open for enumeration with the same discipline: a swap
	// between the stat and this open fails honestly instead of
	// redirecting.
	dirfd, err := unix.Openat(parentfd, base, fdwalkDirFlags, 0)
	if err != nil {
		return mapErr(err)
	}
	dir := os.NewFile(uintptr(dirfd), base)
	// Deleting while enumerating is position-stable on posix filesystems
	// in practice, but posix does not promise it — a skipped entry would
	// strand the final rmdir with ENOTEMPTY. The pass loop is the total
	// answer: re-enumerate after a non-empty verdict, bounded so a
	// hostile refill shape fails honestly rather than spinning forever.
	var walkErr error
	for pass := 0; pass < 8; pass++ {
		if _, err := dir.Seek(0, 0); err != nil {
			dir.Close()
			return mapErr(err)
		}
		for {
			names, rerr := dir.Readdirnames(256)
			for _, name := range names {
				if err := removeAllAtFd(dirfd, name); err != nil && walkErr == nil {
					walkErr = err
				}
			}
			if rerr != nil {
				// io.EOF is enumeration completion; every other error is
				// a real read failure and must surface — treating it as
				// completion would report a partial deletion as done.
				if rerr != io.EOF && walkErr == nil {
					walkErr = rerr
				}
				break
			}
		}
		if walkErr != nil {
			break
		}
		err = unix.Unlinkat(parentfd, base, unix.AT_REMOVEDIR)
		if err == nil {
			dir.Close()
			return nil
		}
		if !errors.Is(err, syscall.ENOTEMPTY) {
			dir.Close()
			return mapErr(err)
		}
		// ENOTEMPTY after a full pass: either enumeration skipped
		// (positional instability) or a hostile/concurrent writer is
		// refilling. Rewind and take another pass; the bound decides.
	}
	dir.Close()
	if walkErr != nil {
		return mapErr(walkErr)
	}
	return fmt.Errorf("%w: directory did not empty after bounded passes", mapErr(syscall.ENOTEMPTY))
}

// renameNoReplacePortable is the never-replaces contract in
// check-then-act form, for platforms with no atomic primitive (the BSD
// family) and as the kernel-fallback shape on linux filesystems where
// renameat2 is unavailable. The check/act gap is honestly documented:
// a target appearing in the gap is replaced — an integrity race inside
// the confined root, never a confinement escape, priced against an
// attacker who can delete inside-root objects directly anyway.
func renameNoReplacePortable(oldParentfd int, from string, newParentfd int, to string) error {
	exists, err := fdwalkObjectExists(newParentfd, to)
	if err != nil {
		return mapErr(err)
	}
	if exists {
		return fmt.Errorf("%w: rename target exists", ErrExist)
	}
	exists, err = fdwalkObjectExists(oldParentfd, from)
	if err != nil {
		return mapErr(err)
	}
	if !exists {
		return fmt.Errorf("%w: rename source", ErrNotExist)
	}
	return mapErr(unix.Renameat(oldParentfd, from, newParentfd, to))
}

// splitParentBase splits a root-relative evaluated spelling for the
// at-syscall layer. The result is posix-shaped because evalRel is built
// from host filepath cleaning on a posix host.
func splitParentBase(rel string) (string, string) {
	dir := filepath.Dir(rel)
	base := filepath.Base(rel)
	return dir, base
}
