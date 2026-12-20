//go:build linux

package files

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// renameNoReplace is the contract's never-replaces truth in atomic form:
// RENAME_NOREPLACE makes the kernel itself the collision verdict, so the
// check/act gap the portable shape documents does not exist at all.
// ErrExist is the honest collision answer either way — the only change
// is WHO decides, and the kernel deciding closes the race.
func renameNoReplace(oldParentfd int, from string, newParentfd int, to string) error {
	err := unix.Renameat2(oldParentfd, from, newParentfd, to, unix.RENAME_NOREPLACE)
	if errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("%w: rename target exists", ErrExist)
	}
	if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EINVAL) {
		// renameat2 predates 5.6-class kernels on some filesystems; the
		// fallback keeps the contract with the documented check/act gap.
		return renameNoReplacePortable(oldParentfd, from, newParentfd, to)
	}
	if errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("%w: rename source", ErrNotExist)
	}
	return mapErr(err)
}
