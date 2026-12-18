// Ref: .teos/adr/ADR-015-insert-no-enter.md — input-context evidence
// gathering. The classification rules are pure (internal/inserttext);
// this file only collects the live evidence they decide over: the
// master's line discipline, the foreground binder's answer, and the
// screen model's alternate-screen state. Local targets only — node
// sessions hold no central screen mirror or process table by deliberate
// privacy architecture, and SSH foreground truth is the bounded scrape.
package session

import (
	"github.com/jedafe/terminu/internal/inserttext"
)

// InputContext classifies the session's live input context for an
// insert-no-enter invocation. Invocation-time, never cached: the whole
// point is what the foreground is doing NOW, and the milliseconds
// between this read and the operator's bytes are the parity-with-typing
// window the ADR prices honestly. Every evidence failure denies — the
// cheap direction.
func (s *ptySession) InputContext() (inserttext.Class, inserttext.Denial) {
	if s.ptmx == nil || s.rec.Target.Kind != "local" {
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
	return inserttext.Classify(ev)
}
