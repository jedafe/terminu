// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — the host half
// of node input-context classification. Positive evidence only, gathered
// at invocation time; the composer class is deliberately absent here —
// it is detection work, and detection is control's plane. The host
// answers base evidence; control decides whether the composer
// escalation applies.
package ptyhost

import (
	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/proc"
)

// handleClassify classifies one session's live input context and answers
// with the evidence frame. Unknown sessions deny explicitly — never a
// silent drop, since central's round trip is timeout-priced.
func (h *Host) handleClassify(f *hcontrol.ClassifyRequest) {
	answer := func(class, denial string, fg proc.Info) {
		ev := &hcontrol.ClassifyEvidence{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TClassifyEvidence},
			OpID:      f.OpID,
			SessionID: f.SessionID,
			Class:     class,
			Denial:    denial,
		}
		if fg.PID != 0 {
			ev.FgPID, ev.FgPGID, ev.FgName = fg.PID, fg.PGID, fg.Name()
		}
		if conn := h.currentConn(); conn != nil {
			_ = writeControl(conn, ev)
		}
	}

	s := h.findSession(f.SessionID)
	if s == nil {
		// a routing fact, not a context verdict — control believed this
		// host owned the session and the ownership evidence has diverged
		// (exit/adoption in flight); the client may retry in a moment
		answer("", string(inserttext.DenyUnknownSession), proc.Info{})
		return
	}
	var ev inserttext.Evidence
	icanon, echo, err := readTermios(s.ptmx)
	if err != nil {
		ev.TermiosErr = true
	} else {
		ev.ICANON, ev.ECHO = icanon, echo
	}
	ev.AltScreen = s.scr.AltScreen()
	fg, ferr := proc.Foreground(s.ptmx)
	if ferr != nil {
		ev.FgErr = true
	} else {
		ev.FgName = fg.Name()
		ev.FgArgv = fg.Argv
	}
	class, denial := inserttext.Classify(ev)
	answer(string(class), string(denial), fg)
}
