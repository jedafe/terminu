//go:build !linux

package nclient

import (
	"os"
	"os/user"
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

// BootID is empty on non-Linux — adoption evidence degrades honestly.
func BootID() string { return "" }

func bootID() string { return "" }
