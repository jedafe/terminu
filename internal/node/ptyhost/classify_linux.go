//go:build linux

// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — node-local
// input-context classification. The host is the only process that owns
// the evidence: the PTY master's line discipline (the slave's exact
// termios on Linux), the foreground binder, and the screen model. It
// runs the same compiled pure classification central's local path runs
// — one taxonomy, two evaluation sites — and answers with class labels
// plus the foreground identity control's composer evaluation needs.
// argv never leaves the host: the interactive-shell heuristic consumes
// it here, inside the trust boundary.
package ptyhost

import (
	"os"

	"golang.org/x/sys/unix"
)

// readTermios mirrors the central session package's master-side read —
// same ioctl, same kernel truth, deliberately duplicated rather than
// shared because the host plane is independently deployable.
func readTermios(ptmx *os.File) (icanon, echo bool, err error) {
	tio, err := unix.IoctlGetTermios(int(ptmx.Fd()), unix.TCGETS)
	if err != nil {
		return false, false, err
	}
	return tio.Lflag&unix.ICANON != 0, tio.Lflag&unix.ECHO != 0, nil
}
