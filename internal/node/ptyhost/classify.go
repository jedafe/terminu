// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — the host half
// of node input-context classification. Positive evidence only, gathered
// at invocation time; the composer class is deliberately absent here —
// it is detection work, and detection is control's plane. The host
// answers base evidence; control decides whether the composer
// escalation applies.
package ptyhost

import (
	"github.com/jedafe/terminu/internal/gate"
	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/proc"
)

// invocationScan is the exactly-correlated composer evidence capture the
// host emits immediately after its base-evidence answer. Capturing here —
// synchronously in classify handling — is the causality guarantee: no scan
// already queued before the invocation can ever be mistaken for it.
type invocationScan struct {
	gateID string
	event  *hcontrol.GateEvent
	grid   []byte
	snapID string
}

// captureInvocationScan captures the live screen at the invocation's own
// instant through the same atomic screen/frontier machinery ordinary gate
// events use. Unavailable/oversize captures produce no correlation token:
// control then has no composer evidence and must deny honestly rather than
// substituting a stale scan.
func (h *Host) captureInvocationScan(s *hostSession, fg proc.Info) *invocationScan {
	ev, z, snapID := h.buildGateEvent(s, gate.ReasonOnDemand.String(), fg)
	if z == nil {
		return nil
	}
	return &invocationScan{gateID: ev.GateID, event: ev, grid: z, snapID: snapID}
}

// handleClassify classifies one session's live input context and answers
// with the evidence frame. Unknown sessions deny explicitly — never a
// silent drop, since central's round trip is timeout-priced.
func (h *Host) handleClassify(f *hcontrol.ClassifyRequest) {
	answer := func(class, denial string, fg proc.Info, scan *invocationScan) {
		ev := &hcontrol.ClassifyEvidence{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TClassifyEvidence},
			OpID:      f.OpID,
			SessionID: f.SessionID,
			Class:     class,
			Denial:    denial,
		}
		if scan != nil {
			ev.ScanGateID = scan.gateID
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
		answer("", string(inserttext.DenyUnknownSession), proc.Info{}, nil)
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
	var scan *invocationScan
	if class == "" {
		// Composer evidence is detection's plane, but its capture is the
		// host's plane. Take it now, before the base answer travels: the
		// correlated gate id can never refer to a pre-invocation pipeline
		// scan, however congested that pipeline happens to be.
		scan = h.captureInvocationScan(s, fg)
	}
	answer(string(class), string(denial), fg, scan)
	if scan != nil {
		h.sendEventPair(s, scan.event, scan.grid, scan.snapID)
	}
}
