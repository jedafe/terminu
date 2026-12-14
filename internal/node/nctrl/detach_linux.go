//go:build linux

package nctrl

import "syscall"

// sysProcAttrDetach separates the host into its own process group —
// control death never propagates a group kill into the PTY plane.
func sysProcAttrDetach() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
