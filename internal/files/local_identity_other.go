//go:build !linux

package files

import "os"

// Non-Linux builds keep the portable weakest honest evidence rather than
// inventing inode truth the platform wrapper does not expose uniformly.
func localFileIdentity(info os.FileInfo) string { return fallbackLocalIdentity(info) }
