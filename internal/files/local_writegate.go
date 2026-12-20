package files

import (
	"fmt"
	"os"
)

// gateHardlinkedWrite is the hard-link honesty boundary, uniform across
// kernel and portable paths. A hard-linked inode inside the root IS the
// same bytes as every other name it carries — possibly outside the root,
// and no path-level check can enumerate where, because posix exposes
// link count but never the link set. Writing through the inside name
// would mutate the outside ones invisibly, so mutation of multiply-
// linked objects refuses as the escape it indistinguishably may be.
// Fresh creations (nlink 1) and singly-linked files pass; truncation is
// ftruncate on the pinned descriptor rather than O_TRUNC at open so the
// check always precedes the first mutating act — never the reverse.
func gateHardlinkedWrite(f *os.File, off int64, name string) (*os.File, error) {
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, mapErr(err)
	}
	if st.IsDir() {
		f.Close()
		return nil, fmt.Errorf("%w: directory is not a byte stream", ErrUnsupported)
	}
	if nlink, ok := nlinkOf(st); ok && nlink > 1 {
		f.Close()
		return nil, fmt.Errorf("%w: %s is multiply-linked — writing it mutates names confinement cannot see", ErrEscapesRoot, name)
	}
	if off == 0 {
		if err := f.Truncate(0); err != nil {
			f.Close()
			return nil, mapErr(err)
		}
	}
	return f, nil
}
