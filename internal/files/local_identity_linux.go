//go:build linux

package files

import (
	"fmt"
	"os"
	"syscall"
)

// localFileIdentity is the strongest cheap mutation evidence the host
// filesystem exposes: device+inode identify replacement, while size and
// nanosecond mtime identify ordinary in-place writes. It is evidence for
// comparison within one deployment, never a portable identity format.
func localFileIdentity(info os.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("dev:%x:ino:%x:size:%d:mtime:%d.%09d", st.Dev, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec)
	}
	return fallbackLocalIdentity(info)
}
