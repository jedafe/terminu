// Ref: .teos/sections/15-remote-node-daemon.md (Node-local detection)
// The PTY host owns the authoritative screen model and trigger surface:
// the same compiled gate as central, foreground binding through
// tcgetpgrp+procfs with PID-reuse protection, and exactly correlated
// gate events — the snapshot's seq is the output frontier its cells
// reflect, never a skewed pair.
package ptyhost

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/jedafe/terminu/internal/gate"
	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/proc"
)

// gateSource adapts one host session to the trigger gate's read surface.
type gateSource struct {
	s *hostSession
}

func (g gateSource) BottomText(rows int) string {
	_, h := g.s.scr.Size()
	y0 := h - rows
	if y0 < 0 {
		y0 = 0
	}
	return g.s.scr.Text(y0, h)
}

func (g gateSource) Cursor() (x, y int, visible bool) { return g.s.scr.Cursor() }

func (g gateSource) Rows() int {
	_, r := g.s.scr.Size()
	return r
}

// Foreground resolves the PTY's foreground process group through
// procfs — the same PID-reuse-protected binder local sessions use.
func (g gateSource) Foreground() (proc.Info, error) {
	return proc.Foreground(g.s.ptmx)
}

// startGate wires the per-session trigger gate with the propagated
// central detection policy — quiescence/scan-scope arrive in the spawn
// frame, never node-local invention.
func (h *Host) startGate(s *hostSession, quiescenceMS, scanBottomRows int) {
	if quiescenceMS <= 0 {
		quiescenceMS = 400 // spec default when central omits — never zero
	}
	if scanBottomRows <= 0 {
		scanBottomRows = 12
	}
	s.gt = gate.New(time.Duration(quiescenceMS)*time.Millisecond, scanBottomRows)
	s.gateDone = make(chan struct{})
	go func() {
		s.gt.Run(s.readDone, gateSource{s})
		close(s.gateDone)
	}()
	go h.consumeGate(s)
}

// consumeGate emits exactly correlated gate events: capture+positions
// read atomically against the read pump, then the event and its
// detection-purpose snapshot write back-to-back under the connection's
// write serialization — no same-session binary frame can interleave.
func (h *Host) consumeGate(s *hostSession) {
	for {
		select {
		case <-h.exitNow:
			return
		case <-s.readDone:
			return
		case e := <-s.gt.Events:
			h.emitGateEvent(s, e)
		}
	}
}

// newGateID mints the gate-correlation token — random, node-local only.
func newGateID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "gt_0000000000000000"
	}
	return "gt_" + hex.EncodeToString(b)
}

// sendEventPair writes the gate event and its detection snapshot as one
// atomic pair — the contract forbids any same-session binary frame
// interleaving between them. Best-effort on a dead connection: the
// evaluation simply never happened centrally, and the next gate event
// carries newer truth.
func (h *Host) sendEventPair(s *hostSession, ev *hcontrol.GateEvent, compressed []byte, snapID string) {
	conn := h.currentConn()
	if conn == nil {
		return
	}
	cbuf, err := hcontrol.EncodeControl(ev)
	if err != nil {
		return
	}
	if compressed == nil {
		// unavailable: the event alone is the whole contract
		_ = conn.WriteFrame(hcontrol.ClassControl, cbuf)
		return
	}
	bbuf, err := hcontrol.EncodeBinary(&hcontrol.BinaryHeader{
		V: 1, Type: hcontrol.BSnapshot, SessionID: s.id,
		Seq:        ev.OutputSeq,
		SnapshotID: snapID,
		Purpose:    hcontrol.PurposeDetection,
		Encoding:   "screen-grid.v1+gzip",
		GateID:     ev.GateID,
	}, compressed)
	if err != nil {
		return
	}
	_ = conn.WriteFramePair(hcontrol.ClassControl, cbuf, hcontrol.ClassBinary, bbuf)
}

// buildGateEvent captures one exactly-correlated gate event. Snapshot
// capture failure degrades to unavailable-with-reason — detection
// degrades honestly rather than evaluating nothing silently.
func (h *Host) buildGateEvent(s *hostSession, trigger string, fg proc.Info) (*hcontrol.GateEvent, []byte, string) {
	// atomic capture: the screen state and the ring frontier are read
	// under the pump's write serialization — seq equality is exact
	s.ioMu.Lock()
	snap := s.scr.Capture()
	_, next := s.ring.positions()
	s.ioMu.Unlock()

	s.mu.Lock()
	epoch := s.inputEpoch
	applied := s.inputApplied
	s.mu.Unlock()

	gp := hcontrol.GateProcess{PID: fg.PID, PGID: fg.PGID, Name: fg.Name()}
	payload, cls := encodeCapture(snap, h.cfg.SnapshotMaxBytes())
	ev := &hcontrol.GateEvent{
		Envelope:        hcontrol.Envelope{V: 1, Type: hcontrol.TGateEvent},
		SessionID:       s.id,
		GateID:          newGateID(),
		Trigger:         trigger,
		OutputSeq:       next,
		InputEpoch:      epoch,
		InputAppliedSeq: applied,
		Process:         gp,
	}
	if cls != "" {
		ev.Snapshot = "unavailable"
		ev.SnapshotErr = cls
		return ev, nil, ""
	}
	z, err := gridv1.Compress(payload)
	if err != nil {
		ev.Snapshot = "unavailable"
		ev.SnapshotErr = SnapErrCaptureFailed
		return ev, nil, ""
	}
	if zlen := len(z) + 1024; zlen > h.cfg.MaxFrameBytes() {
		ev.Snapshot = "unavailable"
		ev.SnapshotErr = SnapErrOversize
		return ev, nil, ""
	}
	ev.Snapshot = "available"
	return ev, z, newSnapshotID()
}

// emitGateEvent captures and writes one correlated ordinary gate event.
func (h *Host) emitGateEvent(s *hostSession, e gate.Event) {
	h.log.Debug("gate event", "session", s.id, "trigger", e.Reason.String(), "fg", e.FG.Name(), "pid", e.FG.PID)
	ev, z, snapID := h.buildGateEvent(s, e.Reason.String(), e.FG)
	h.sendEventPair(s, ev, z, snapID)
}
