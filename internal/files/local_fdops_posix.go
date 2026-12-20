//go:build darwin || freebsd || netbsd || openbsd

package files

// Ref: .teos/sections/07-file-manager.md — two-layer confinement. These
// platforms have no openat2, but they are not confined to the racy
// evaluate-then-use path: fd-anchored component walking (local_fdwalk.go)
// is race-proof on every posix system, so these operation bodies dispatch
// straight to it. The layer's one honest constraint versus openat2 is
// documented there: posix has no O_PATH, so anchors are O_RDONLY and
// traversal requires read permission on the directories crossed.

import (
	"os"
)

func statObjectFd(cp confinedPath) (os.FileInfo, error) {
	return fdwalkStatObject(cp)
}

func statFollowFd(cp confinedPath) (os.FileInfo, error) {
	return fdwalkStatFollow(cp)
}

func openReadFd(cp confinedPath, off int64) (*os.File, error) {
	return fdwalkOpenRead(cp, off)
}

func openWriteFd(cp confinedPath, off int64) (*os.File, error) {
	return fdwalkOpenWrite(cp, off)
}

func openDirFd(cp confinedPath) (*os.File, error) {
	return fdwalkOpenDir(cp)
}

func mkdirFd(cp confinedPath) error {
	return fdwalkMkdir(cp)
}

func renameFd(cpFrom, cpTo confinedPath) error {
	return fdwalkRename(cpFrom, cpTo)
}

func deleteFd(cp confinedPath, recursive bool) error {
	return fdwalkDelete(cp, recursive)
}
