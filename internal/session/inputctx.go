// Ref: .teos/adr/ADR-015-insert-no-enter.md — input-context evidence
// gathering. The classification rules are pure (internal/inserttext);
// this file only collects the live evidence they decide over. Local
// targets read the master's line discipline, the foreground binder, and
// the screen model synchronously; SSH targets gather the same evidence
// classes through invocation-time brokered probes against the endpoint
// plus the central screen mirror (zero-staleness standard, amendment A8);
// node sessions classify node-local through the machine-channel
// classify_request/classify_result exchange — no central screen mirror
// or process table exists for them by deliberate privacy architecture.
package session

import (
	"context"

	"github.com/jedafe/terminu/internal/inserttext"
)

// InputContext classifies the session's live input context for an
// insert-no-enter invocation. Invocation-time, never cached: the whole
// point is what the foreground is doing NOW, and the milliseconds
// between this read and the operator's bytes are the parity-with-typing
// window the ADR prices honestly. Every evidence failure denies — the
// cheap direction.
func (s *ptySession) InputContext(ctx context.Context) (inserttext.Class, inserttext.Denial) {
	switch s.rec.Target.Kind {
	case "local":
		return s.inputContextLocal()
	case "ssh":
		return s.inputContextSSH(ctx)
	default:
		return "", inserttext.DenyUnsupportedTarget
	}
}

// inputContextLocal is the synchronous central-side evidence path:
// master termios (the slave's line discipline exactly, on Linux),
// screen-model alt state, foreground binding — plus the amendment A2
// composer re-detection, which runs over one frozen frame through the
// session's bound adapter when every link of its evidence chain holds.
func (s *ptySession) inputContextLocal() (inserttext.Class, inserttext.Denial) {
	if s.ptmx == nil {
		return "", inserttext.DenyUnsupportedTarget
	}
	var ev inserttext.Evidence
	icanon, echo, err := readTermios(s.ptmx)
	if err != nil {
		ev.TermiosErr = true
	} else {
		ev.ICANON, ev.ECHO = icanon, echo
	}
	ev.AltScreen = s.scr.AltScreen()
	if fg, err := s.Foreground(); err != nil {
		ev.FgErr = true
	} else {
		ev.FgName = fg.Name()
		ev.FgArgv = fg.Argv
	}
	ev.Composer = s.mgr.reg.composerEvidence(s)
	return inserttext.Classify(ev)
}
