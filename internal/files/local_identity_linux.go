//go:build linux

package files

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// localFileIdentity is the strongest cheap mutation evidence the host
// filesystem exposes: device+inode identify replacement, while size and
// nanosecond mtime identify ordinary in-place writes. It is evidence for
// comparison within one deployment, never a portable identity format.
// Both stat spellings are accepted — the fd confinement layers carry
// unix.Stat_t, os-package stats carry syscall.Stat_t; both are the one
// host truth.
func localFileIdentity(info os.FileInfo) string {
	switch st := info.Sys().(type) {
	case *syscall.Stat_t:
		return fmt.Sprintf("dev:%x:ino:%x:size:%d:mtime:%d.%09d", st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec)
	case *unix.Stat_t:
		return fmt.Sprintf("dev:%x:ino:%x:size:%d:mtime:%d.%09d", st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec)
	}
	return fallbackLocalIdentity(info)
}
