//go:build linux

package files

import (
	"sync"

	"golang.org/x/sys/unix"
)

// Ref: .teos/sections/07-file-manager.md — kernel-enforced confinement.
// openat2(2) with RESOLVE_BENEATH|RESOLVE_NO_MAGICLINKS makes resolution
// and use one atomic syscall: userspace evaluates symlinks with correct
// host-absolute semantics and hands the kernel a root-relative,
// symlink-free evaluated spelling; the kernel then proves at use time
// that resolution never leaves the pinned root — closing the
// evaluation/use gap the userspace check alone cannot. Kernels older
// than 5.6 lack the syscall entirely; availability is probed once and
// absence degrades honestly to the portable evaluate-then-use path with
// its documented priced race, never to a boot failure.

var openat2Availability struct {
	once sync.Once
	ok   bool
}

func openat2Supported() bool {
	openat2Availability.once.Do(func() {
		// The probe shape must itself be a legal confined resolution: "/"
		// is never BENEATH the working directory and would false-negative
		// the entire layer with EXDEV, while "." is trivially beneath it.
		fd, err := unix.Openat2(unix.AT_FDCWD, ".", &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS,
		})
		if err == nil {
			_ = unix.Close(fd)
			openat2Availability.ok = true
			return
		}
		// ENOSYS is the absent-syscall answer; EINVAL/EPERM shapes (seccomp
		// filtering, unknown flags) mean the same for our purposes: the
		// kernel contract is not available and the portable path owns truth.
		openat2Availability.ok = false
	})
	return openat2Availability.ok
}

// resolveFlags is the confinement contract in kernel form: resolution
// must stay beneath the dirfd subtree absolutely, and magic links
// (procfs-class kernel objects) never resolve at all.
const confinedResolveFlags = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS

// openRootFd pins one evaluated root as a resolution anchor for a single
// operation batch. O_PATH is the capability shape: no read permission
// needed on the root itself, and the descriptor names the object even if
// the path is later unmounted-over or renamed — confinement anchors to
// the object, not the spelling.
func openRootFd(root string) (int, error) {
	return unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// openatInRoot resolves rel beneath dirfd atomically per the confinement
// flags and returns the descriptor. The caller owns closing it.
func openatInRoot(dirfd int, rel string, flags uint64, mode uint32) (int, error) {
	return unix.Openat2(dirfd, rel, &unix.OpenHow{
		Flags:   flags | unix.O_CLOEXEC,
		Mode:    uint64(mode),
		Resolve: confinedResolveFlags,
	})
}
