//go:build linux

package files

// Ref: .teos/sections/07-file-manager.md — two-layer confinement. The
// eager userspace evaluation layer produces honest escape rejections and
// correct host-absolute symlink semantics; the kernel layer (Linux
// openat2 RESOLVE_BENEATH) makes resolution atomic with use, closing the
// evaluation/use gap. Every helper here branches exactly once per process
// on probe truth: kernel enforcement where available, portable
// evaluate-then-use elsewhere — the portable path is the documented
// priced race, never a silent downgrade of the honesty layer.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// fdFileInfo adapts a syscall.Stat_t to os.FileInfo so downstream truth
// (kind, identity, size/mtime) flows through the same shapes regardless
// of which confinement layer produced it.
type fdFileInfo struct {
	name string
	st   syscall.Stat_t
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
func (fi *fdFileInfo) ModTime() time.Time {
	return time.Unix(fi.st.Mtim.Sec, fi.st.Mtim.Nsec)
}
func (fi *fdFileInfo) IsDir() bool            { return fi.Mode().IsDir() }
func (fi *fdFileInfo) Sys() interface{}       { return &fi.st }
func (fi *fdFileInfo) nlink() uint64          { return fi.st.Nlink }
func (fi *fdFileInfo) statT() *syscall.Stat_t { return &fi.st }

// mapKernelErr translates openat2/at-operation failures into the
// provider contract vocabulary. EXDEV with RESOLVE_BENEATH is the kernel
// saying resolution left the confined subtree — that IS the escape
// verdict, enforced at use time, and it maps to the same honest refusal
// the eager layer produces.
func mapKernelErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EXDEV):
		return fmt.Errorf("%w: kernel resolution exited the confined root", ErrEscapesRoot)
	default:
		return mapErr(err)
	}
}

// withRootFd pins the evaluated root for one operation batch. The pin is
// per-operation rather than provider-lifetime deliberately: no fd
// lifecycle leaks into tests or long-running processes, and the pin cost
// is two syscalls against an operation that already costs several.
func withRootFd(root string, fn func(rfd int) error) error {
	rfd, err := openRootFd(root)
	if err != nil {
		return mapKernelErr(err)
	}
	defer unix.Close(rfd)
	return fn(rfd)
}

// statObjectFd is object truth (lstat semantics) through the kernel
// layer: the parent chain is the evaluated, symlink-free spelling pinned
// beneath the root, and the terminal object is opened with O_NOFOLLOW —
// a symlink is stat-ed as the link object it is, never what it points at.
func statObjectFd(cp confinedPath) (os.FileInfo, error) {
	if !openat2Supported() {
		return os.Lstat(cp.lexical)
	}
	var info os.FileInfo
	err := withRootFd(cp.root, func(rfd int) error {
		parentfd, err := openatInRoot(rfd, cp.evalParentRel, unix.O_PATH|unix.O_DIRECTORY, 0)
		if err != nil {
			return mapKernelErr(err)
		}
		defer unix.Close(parentfd)
		objfd, err := unix.Openat2(parentfd, cp.base, &unix.OpenHow{
			Flags: unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		})
		if err != nil {
			return mapKernelErr(err)
		}
		defer unix.Close(objfd)
		var st syscall.Stat_t
		if err := syscall.Fstat(objfd, &st); err != nil {
			return mapKernelErr(err)
		}
		info = &fdFileInfo{name: cp.base, st: st}
		return nil
	})
	return info, err
}

// statFollowFd is transfer metadata truth through the kernel layer:
// terminal symlinks resolve (within confinement — the evaluated spelling
// is already link-free in the stable state) and the result describes the
// bytes the read/write path would reach.
func statFollowFd(cp confinedPath) (os.FileInfo, error) {
	if !openat2Supported() {
		return os.Stat(cp.lexical)
	}
	var info os.FileInfo
	err := withRootFd(cp.root, func(rfd int) error {
		objfd, err := openatInRoot(rfd, cp.evalRel, unix.O_PATH, 0)
		if err != nil {
			return mapKernelErr(err)
		}
		defer unix.Close(objfd)
		var st syscall.Stat_t
		if err := syscall.Fstat(objfd, &st); err != nil {
			return mapKernelErr(err)
		}
		info = &fdFileInfo{name: filepath.Base(cp.lexical), st: st}
		return nil
	})
	return info, err
}

// openReadFd opens the evaluated target atomically confined. The dir
// rejection and the seek shape match the portable path exactly so
// callers share one downstream flow.
func openReadFd(cp confinedPath, off int64) (*os.File, error) {
	if !openat2Supported() {
		st, err := os.Stat(cp.lexical)
		if err != nil {
			return nil, mapErr(err)
		}
		if st.IsDir() {
			return nil, fmt.Errorf("%w: directory is not a byte stream", ErrUnsupported)
		}
		f, err := os.Open(cp.lexical)
		if err != nil {
			return nil, mapErr(err)
		}
		if _, err := f.Seek(off, 0); err != nil {
			f.Close()
			return nil, err
		}
		return f, nil
	}
	var file *os.File
	err := withRootFd(cp.root, func(rfd int) error {
		fd, err := openatInRoot(rfd, cp.evalRel, unix.O_RDONLY, 0)
		if err != nil {
			return mapKernelErr(err)
		}
		f := os.NewFile(uintptr(fd), cp.lexical)
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return mapKernelErr(err)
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

// openWriteFd opens the evaluated target for positional writes atomically
// confined. Creation semantics are unchanged: the evaluated spelling is
// exactly where the kernel's own symlink-following would have created —
// userspace already resolved the chain with correct host semantics.
func openWriteFd(cp confinedPath, off int64) (*os.File, error) {
	if !openat2Supported() {
		f, err := os.OpenFile(cp.lexical, os.O_WRONLY|os.O_CREATE, 0644)
		if err != nil {
			return nil, mapErr(err)
		}
		return gateHardlinkedWrite(f, off, cp.lexical)
	}
	var file *os.File
	err := withRootFd(cp.root, func(rfd int) error {
		fd, err := openatInRoot(rfd, cp.evalRel, uint64(unix.O_WRONLY|unix.O_CREAT), 0644)
		if err != nil {
			return mapKernelErr(err)
		}
		file = os.NewFile(uintptr(fd), cp.lexical)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return gateHardlinkedWrite(file, off, cp.lexical)
}

// openDirFd opens the evaluated directory atomically confined for
// enumeration. The returned file's name is the lexical path so child
// DirEntry.Info() resolution keeps working through the same shapes the
// portable path produced.
func openDirFd(cp confinedPath) (*os.File, error) {
	if !openat2Supported() {
		f, err := os.Open(cp.lexical)
		if err != nil {
			return nil, mapErr(err)
		}
		return f, nil
	}
	var file *os.File
	err := withRootFd(cp.root, func(rfd int) error {
		fd, err := openatInRoot(rfd, cp.evalRel, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			return mapKernelErr(err)
		}
		file = os.NewFile(uintptr(fd), cp.lexical)
		return nil
	})
	return file, err
}

// splitParentBase splits a root-relative evaluated spelling for the
// at-syscall layer. The result is posix-shaped because evalRel is built
// from host filepath cleaning on a posix host.
func splitParentBase(rel string) (string, string) {
	dir := filepath.Dir(rel)
	base := filepath.Base(rel)
	return dir, base
}

func mkdirFd(cp confinedPath) error {
	if !openat2Supported() {
		return mapErr(os.Mkdir(cp.lexical, 0755))
	}
	return withRootFd(cp.root, func(rfd int) error {
		parentRel, base := splitParentBase(cp.evalRel)
		parentfd, err := openatInRoot(rfd, parentRel, unix.O_PATH|unix.O_DIRECTORY, 0)
		if err != nil {
			return mapKernelErr(err)
		}
		defer unix.Close(parentfd)
		return mapKernelErr(unix.Mkdirat(parentfd, base, 0755))
	})
}

// objectExistsFd probes the terminal object without following it —
// rename's never-replaces pre-check.
func objectExistsFd(parentfd int, base string) (bool, error) {
	fd, err := unix.Openat2(parentfd, base, &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
	})
	if err == nil {
		unix.Close(fd)
		return true, nil
	}
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	return false, err
}

func renameFd(cpFrom, cpTo confinedPath) error {
	if !openat2Supported() {
		if _, err := os.Lstat(cpTo.lexical); err == nil {
			return fmt.Errorf("%w: rename target exists", ErrExist)
		} else if !os.IsNotExist(err) {
			return mapErr(err)
		}
		if _, err := os.Lstat(cpFrom.lexical); err != nil {
			return mapErr(err)
		}
		return mapErr(os.Rename(cpFrom.lexical, cpTo.lexical))
	}
	return withRootFd(cpFrom.root, func(rfdFrom int) error {
		return withRootFd(cpTo.root, func(rfdTo int) error {
			oldParent, err := openatInRoot(rfdFrom, cpFrom.evalParentRel, unix.O_PATH|unix.O_DIRECTORY, 0)
			if err != nil {
				return mapKernelErr(err)
			}
			defer unix.Close(oldParent)
			newParent, err := openatInRoot(rfdTo, cpTo.evalParentRel, unix.O_PATH|unix.O_DIRECTORY, 0)
			if err != nil {
				return mapKernelErr(err)
			}
			defer unix.Close(newParent)
			// Contract rename never replaces: target collision is ErrExist,
			// checked before the kernel's silently-replacing semantics run.
			// Same check/act gap as the portable path — honesty, not security,
			// because confinement is proven atomically for both ends.
			exists, err := objectExistsFd(newParent, cpTo.base)
			if err != nil {
				return mapKernelErr(err)
			}
			if exists {
				return fmt.Errorf("%w: rename target exists", ErrExist)
			}
			exists, err = objectExistsFd(oldParent, cpFrom.base)
			if err != nil {
				return mapKernelErr(err)
			}
			if !exists {
				return fmt.Errorf("%w: rename source", ErrNotExist)
			}
			return mapKernelErr(unix.Renameat(oldParent, cpFrom.base, newParent, cpTo.base))
		})
	})
}

func deleteFd(cp confinedPath, recursive bool) error {
	if !openat2Supported() {
		if _, err := os.Lstat(cp.lexical); err != nil {
			return mapErr(err)
		}
		if recursive {
			return mapErr(os.RemoveAll(cp.lexical))
		}
		return mapErr(os.Remove(cp.lexical))
	}
	return withRootFd(cp.root, func(rfd int) error {
		parentfd, err := openatInRoot(rfd, cp.evalParentRel, unix.O_PATH|unix.O_DIRECTORY, 0)
		if err != nil {
			return mapKernelErr(err)
		}
		defer unix.Close(parentfd)
		if recursive {
			return removeAllAtFd(parentfd, cp.base)
		}
		// unlinkat without flags removes non-directories; AT_REMOVEDIR
		// removes directories. The two-step is deterministic — never a
		// stat-then-act guess at which the object is.
		err = unix.Unlinkat(parentfd, cp.base, 0)
		if errors.Is(err, syscall.EISDIR) {
			err = unix.Unlinkat(parentfd, cp.base, unix.AT_REMOVEDIR)
		}
		return mapKernelErr(err)
	})
}

// removeAllAtFd is the race-safe recursive delete: descent pins each
// directory by descriptor, terminal symlinks are never followed (a link
// is deleted as the object it is), and no path string is ever
// re-resolved — a hostile swap inside the tree cannot redirect the walk
// outside the pinned chain, because there is no chain but the pinned
// one. Directory hard links do not exist on posix, so cycles are
// impossible by construction.
func removeAllAtFd(parentfd int, base string) error {
	objfd, err := unix.Openat2(parentfd, base, &unix.OpenHow{
		Flags: unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
	})
	if err != nil {
		return mapKernelErr(err)
	}
	var st syscall.Stat_t
	ferr := syscall.Fstat(objfd, &st)
	unix.Close(objfd)
	if ferr != nil {
		return mapKernelErr(ferr)
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return mapKernelErr(unix.Unlinkat(parentfd, base, 0))
	}
	// A real directory — O_NOFOLLOW above proved the object is not a link.
	// Open it for enumeration with the same nofollow discipline: a swap
	// between the stat and this open fails honestly instead of redirecting.
	dirfd, err := unix.Openat2(parentfd, base, &unix.OpenHow{
		Flags: unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC,
	})
	if err != nil {
		return mapKernelErr(err)
	}
	dir := os.NewFile(uintptr(dirfd), base)
	// Deleting while enumerating is position-stable on Linux filesystems
	// in practice, but posix does not promise it — a skipped entry would
	// strand the final rmdir with ENOTEMPTY. The pass loop is the total
	// answer: re-enumerate after a non-empty verdict, bounded so a
	// hostile refill shape fails honestly rather than spinning forever.
	var walkErr error
	for pass := 0; pass < 8; pass++ {
		if _, err := dir.Seek(0, 0); err != nil {
			dir.Close()
			return mapKernelErr(err)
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
			return mapKernelErr(err)
		}
		// ENOTEMPTY after a full pass: either enumeration skipped
		// (positional instability) or a hostile/concurrent writer is
		// refilling. Rewind and take another pass; the bound decides.
	}
	dir.Close()
	if walkErr != nil {
		return mapKernelErr(walkErr)
	}
	return fmt.Errorf("%w: directory did not empty after bounded passes", mapKernelErr(syscall.ENOTEMPTY))
}
