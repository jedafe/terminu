//go:build freebsd || netbsd || openbsd

package files

// The BSD family carries no atomic no-replace rename primitive: the
// portable check-then-act shape owns truth with its documented gap.
func renameNoReplace(oldParentfd int, from string, newParentfd int, to string) error {
	return renameNoReplacePortable(oldParentfd, from, newParentfd, to)
}
