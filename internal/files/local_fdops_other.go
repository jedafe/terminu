//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd

package files

// Portable operation bodies for platforms outside the posix openat
// family (windows and the unenumerated remainder): the fd-anchored walk
// cannot exist without the at-syscall family, so every operation here is
// the evaluate-then-use path with its documented priced race — the one
// platform shape where the evaluation/use gap genuinely remains. The
// helpers mirror local_fdops.go exactly so operation code in local.go
// stays platform-blind.

import (
	"fmt"
	"os"
)

func statObjectFd(cp confinedPath) (os.FileInfo, error) {
	return os.Lstat(cp.lexical)
}

func statFollowFd(cp confinedPath) (os.FileInfo, error) {
	return os.Stat(cp.lexical)
}

func openReadFd(cp confinedPath, off int64) (*os.File, error) {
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

func openWriteFd(cp confinedPath, off int64) (*os.File, error) {
	f, err := os.OpenFile(cp.lexical, os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		return nil, mapErr(err)
	}
	return gateHardlinkedWrite(f, off, cp.lexical)
}

func openDirFd(cp confinedPath) (*os.File, error) {
	f, err := os.Open(cp.lexical)
	if err != nil {
		return nil, mapErr(err)
	}
	return f, nil
}

func mkdirFd(cp confinedPath) error {
	return mapErr(os.Mkdir(cp.lexical, 0755))
}

func renameFd(cpFrom, cpTo confinedPath) error {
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

func deleteFd(cp confinedPath, recursive bool) error {
	if _, err := os.Lstat(cp.lexical); err != nil {
		return mapErr(err)
	}
	if recursive {
		return mapErr(os.RemoveAll(cp.lexical))
	}
	return mapErr(os.Remove(cp.lexical))
}
