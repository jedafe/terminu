//go:build linux || darwin || freebsd || netbsd || openbsd

package files

import (
	"time"

	"golang.org/x/sys/unix"
)

// statMtime extracts modification truth. The x/sys generation spells
// the field Mtim uniformly across linux and the BSD/darwin family even
// where the host libc spells it differently — one extraction serves
// every posix platform.
func statMtime(st *unix.Stat_t) time.Time {
	return time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
}
