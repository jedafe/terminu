//go:build !linux

package nctrl

import "syscall"

func sysProcAttrDetach() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
