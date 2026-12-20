//go:build linux

package files

// Ref: .teos/sections/07-file-manager.md — two-layer confinement. The
// eager userspace evaluation layer produces honest escape rejections and
// correct host-absolute symlink semantics; the kernel layer (Linux
// openat2 RESOLVE_BENEATH) makes resolution atomic with use, closing the
// evaluation/use gap. Every helper here branches exactly once per process
// on probe truth: kernel enforcement where available, fd-anchored
// component walking (local_fdwalk.go) on kernels older than 5.6 — race-
// proof either way; the racy evaluate-then-use path no longer exists on
// any posix platform.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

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
		return fdwalkStatObject(cp)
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
		var st unix.Stat_t
		if err := unix.Fstat(objfd, &st); err != nil {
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
		return fdwalkStatFollow(cp)
	}
	var info os.FileInfo
	err := withRootFd(cp.root, func(rfd int) error {
		objfd, err := openatInRoot(rfd, cp.evalRel, unix.O_PATH, 0)
		if err != nil {
			return mapKernelErr(err)
		}
		defer unix.Close(objfd)
		var st unix.Stat_t
		if err := unix.Fstat(objfd, &st); err != nil {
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
		return fdwalkOpenRead(cp, off)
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
		return fdwalkOpenWrite(cp, off)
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
		return fdwalkOpenDir(cp)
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

func mkdirFd(cp confinedPath) error {
	if !openat2Supported() {
		return fdwalkMkdir(cp)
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

func renameFd(cpFrom, cpTo confinedPath) error {
	if !openat2Supported() {
		return fdwalkRename(cpFrom, cpTo)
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
			// Contract rename never replaces — RENAME_NOREPLACE makes
			// the kernel itself the collision verdict, closing even the
			// honesty gap the check-then-act shape priced. Confinement
			// is already proven atomically for both pinned parents.
			return renameNoReplace(oldParent, cpFrom.base, newParent, cpTo.base)
		})
	})
}

func deleteFd(cp confinedPath, recursive bool) error {
	if !openat2Supported() {
		return fdwalkDelete(cp, recursive)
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
