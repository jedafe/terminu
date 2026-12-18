//go:build !linux

package session

import (
	"errors"
	"os"
)

// readTermios is unsupported off Linux — evidence unavailability denies
// classification, which is the honest cheap direction (ADR-015).
func readTermios(ptmx *os.File) (icanon, echo bool, err error) {
	return false, false, errors.New("termios evidence unsupported on this platform")
}
