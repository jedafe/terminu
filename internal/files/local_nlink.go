//go:build linux || darwin || freebsd || netbsd || openbsd

package files

import (
	"os"
	"syscall"
)

// nlinkOf extracts the link count from stat truth. The conversion widens
// deliberately — darwin carries uint16, linux uint64 — because the gate
// only compares against one.
func nlinkOf(info os.FileInfo) (uint64, bool) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink), true
	}
	return 0, false
}
