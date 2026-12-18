//go:build linux

package session

import (
	"os"

	"golang.org/x/sys/unix"
)

// readTermios reads the line-discipline state through the PTY master.
// On Linux the master's termios reflects the slave's settings exactly —
// verified against live zsh/bash/fish/cat/python readers — so the side
// terminu already owns carries precise canonical/raw and echo evidence
// without touching the child or inferring anything from the screen.
func readTermios(ptmx *os.File) (icanon, echo bool, err error) {
	tio, err := unix.IoctlGetTermios(int(ptmx.Fd()), unix.TCGETS)
	if err != nil {
		return false, false, err
	}
	return tio.Lflag&unix.ICANON != 0, tio.Lflag&unix.ECHO != 0, nil
}
