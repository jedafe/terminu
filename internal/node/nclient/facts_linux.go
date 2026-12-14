//go:build linux

package nclient

import (
	"os"
	"os/user"
	"strings"
)

func hostname() string {
	h, _ := os.Hostname()
	return h
}

func osUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

// BootID is the machine boot identity — adoption/reboot evidence.
func BootID() string {
	buf, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(buf))
}

func bootID() string { return BootID() }
