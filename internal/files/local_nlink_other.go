//go:build !linux && !darwin && !freebsd && !netbsd && !openbsd

package files

import "os"

// Platforms without uniform unix stat truth cannot answer link count —
// the hard-link gate degrades to absence rather than pretending.
func nlinkOf(info os.FileInfo) (uint64, bool) { return 0, false }
