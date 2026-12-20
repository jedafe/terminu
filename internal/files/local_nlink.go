//go:build linux || darwin || freebsd || netbsd || openbsd

package files

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// nlinkOf extracts the link count from stat truth. Two stat shapes flow
// through the provider: the fd confinement layers produce unix.Stat_t,
// while os.File.Stat in the write gate produces syscall.Stat_t — both
// are the host's one truth in two type spellings. The conversion widens
// deliberately — darwin carries uint16, linux uint64 — because the gate
// only compares against one.
func nlinkOf(info os.FileInfo) (uint64, bool) {
	switch st := info.Sys().(type) {
	case *syscall.Stat_t:
		return uint64(st.Nlink), true
	case *unix.Stat_t:
		return uint64(st.Nlink), true
	}
	return 0, false
}
