//go:build darwin

package files

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

// renameNoReplace is the contract's never-replaces truth in atomic form:
// RENAME_EXCL makes the kernel itself the collision verdict — same
// atomicity shape as linux RENAME_NOREPLACE, different vendor spelling.
func renameNoReplace(oldParentfd int, from string, newParentfd int, to string) error {
	err := unix.RenameatxNp(oldParentfd, from, newParentfd, to, unix.RENAME_EXCL)
	if errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("%w: rename target exists", ErrExist)
	}
	if errors.Is(err, syscall.ENOENT) {
		return fmt.Errorf("%w: rename source", ErrNotExist)
	}
	return mapErr(err)
}
