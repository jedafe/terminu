// Ref: .teos/sections/15-remote-node-daemon.md (PTY-host IPC contract)
// The ordered dispatch loop: one goroutine consumes control/binary frames
// per connection incarnation. Input is applied synchronously here so
// positions are exact — the tradeoff is that a blocked write to a
// non-reading foreground stalls dispatch (7.04 documented flow-control
// behavior, matching central's per-client write semantics).
package ptyhost

import (
	"errors"
	"fmt"
	"syscall"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

// dispatch consumes frames for one connection incarnation. Any transport
// or protocol failure ends the incarnation — the connection boundary
// itself is the finalization trigger.
func (h *Host) dispatch(conn *hcontrol.Conn) error {
	for {
		class, payload, err := conn.ReadFrame()
		if err != nil {
			h.clearConn(conn)
			return err
		}
		switch class {
		case hcontrol.ClassControl:
			frame, err := hcontrol.DecodeControl(payload)
			if err != nil {
				// the error frame is the only close-reason channel this
				// IPC has — emit it best-effort before the fatal close
				h.sendError(conn, "protocol_error", err.Error(), "", "")
				h.clearConn(conn)
				return err
			}
			if perr := h.dispatchControl(frame); perr != nil {
				h.log.Warn("host protocol error — connection fatal", "err", perr)
				h.sendError(conn, "protocol_error", perr.Error(), "", "")
				h.clearConn(conn)
				return perr
			}
		case hcontrol.ClassBinary:
			hdr, data, err := hcontrol.DecodeBinary(payload)
			if err != nil {
				h.sendError(conn, "protocol_error", err.Error(), "", "")
				h.clearConn(conn)
				return err
			}
			if hdr.Type != hcontrol.BInput {
				err := errors.New("hcontrol: unexpected binary type " + hdr.Type + " — only input flows control→host")
				h.sendError(conn, "protocol_error", err.Error(), "", hdr.SessionID)
				h.clearConn(conn)
				return err
			}
			if perr := h.handleInput(hdr, data); perr != nil {
				h.sendError(conn, "protocol_error", perr.Error(), "", hdr.SessionID)
				h.clearConn(conn)
				return perr
			}
		}
	}
}

// protocolError is a wire-contract violation — connection-fatal.
type protocolError struct{ msg string }

func (e *protocolError) Error() string { return e.msg }

func perrf(format string, args ...any) *protocolError {
	return &protocolError{msg: fmt.Sprintf(format, args...)}
}

func (h *Host) dispatchControl(frame any) error {
	switch f := frame.(type) {
	case *hcontrol.Spawn:
		h.handleSpawn(f)
	case *hcontrol.Terminate:
		h.handleTerminate(f)
	case *hcontrol.Resize:
		h.handleResize(f)
	case *hcontrol.StreamResume:
		return h.handleStreamResume(f)
	case *hcontrol.StreamClose:
		h.handleStreamClose(f)
	case *hcontrol.OutputGrant:
		h.handleOutputGrant(f)
	case *hcontrol.InputReset:
		return h.handleInputReset(f)
	case *hcontrol.InputFinalAck:
		h.handleInputFinalAck(f)
	case *hcontrol.ScanRequest:
		// a scan request, never a command to manufacture a changed state:
		// the ordinary gate evaluates with trigger on_demand
		if sess := h.findSession(f.SessionID); sess != nil && sess.gt != nil {
			sess.gt.Request()
		}
	case *hcontrol.SnapshotRequest:
		h.handleSnapshotRequest(f)
	case *hcontrol.ClassifyRequest:
		h.handleClassify(f)
	case *hcontrol.RetireWhenEmpty:
		h.handleRetire()
	case *hcontrol.Error:
		h.log.Debug("control error frame", "code", f.Code, "message", f.Message)
	default:
		return perrf("unexpected control type %T control→host", frame)
	}
	return nil
}

func (h *Host) sendError(conn *hcontrol.Conn, code, message, opID, sessionID string) {
	if len(message) > 200 {
		message = message[:200]
	}
	_ = writeControl(conn, &hcontrol.Error{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TError},
		Code:      code,
		Message:   message,
		OpID:      opID,
		SessionID: sessionID,
	})
}

// findSession looks up a live session.
func (h *Host) findSession(id string) *hostSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[id]
}

// handleTerminate applies real PTY process-group semantics: TERM, grace,
// KILL — operator termination distinct from host death or transport loss.
func (h *Host) handleTerminate(t *hcontrol.Terminate) {
	s := h.findSession(t.SessionID)
	if s == nil {
		if conn := h.currentConn(); conn != nil {
			h.sendError(conn, "unknown_session", "no live session for terminate", t.OpID, t.SessionID)
		}
		return
	}
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		if conn := h.currentConn(); conn != nil {
			h.sendError(conn, "already_exited", "session already exited", t.OpID, t.SessionID)
		}
		return
	}
	if s.terminating {
		s.mu.Unlock()
		return // idempotent — termination already in flight
	}
	s.terminating = true
	s.mu.Unlock()
	go func() {
		// process-group TERM — Setsid made the child a group leader
		pgid := s.cmd.Process.Pid
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case <-s.readDone:
		case <-time.After(killGrace):
		}
		s.mu.Lock()
		stillAlive := !s.exited
		s.mu.Unlock()
		if stillAlive {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	}()
}

// handleResize applies clamped dimensions and reports applied truth.
func (h *Host) handleResize(r *hcontrol.Resize) {
	s := h.findSession(r.SessionID)
	if s == nil {
		return
	}
	cols, rows := clampDims(r.Cols, r.Rows)
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return
	}
	changed := s.cols != cols || s.rows != rows
	s.mu.Unlock()
	if !changed {
		return
	}
	// applied truth only: reported dimensions change after the ioctl
	// succeeds — never central's merely requested values
	if err := setWinsize(s.ptmx, cols, rows); err != nil {
		h.log.Debug("resize ioctl failed — dimensions unchanged", "session", s.id, "err", err)
		return
	}
	s.mu.Lock()
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	s.scr.Resize(cols, rows)
	// layout changed — the prompt may sit outside the old scan scope;
	// same discipline as the local session Resize: the gate re-evaluates
	if s.gt != nil {
		s.gt.Request()
	}
	h.sendStreamState(s, "", "")
}

// sendStreamState emits current per-session truth. snapID/snapErr carry a
// resume capture's outcome — exactly one is non-empty when a checkpoint
// capture was attempted, empty in every other context.
func (h *Host) sendStreamState(s *hostSession, snapID, snapErr string) {
	s.mu.Lock()
	st := &hcontrol.StreamState{
		Envelope:    hcontrol.Envelope{V: 1, Type: hcontrol.TStreamState},
		SessionID:   s.id,
		Generation:  h.generation,
		Instance:    h.instance,
		Cols:        s.cols,
		Rows:        s.rows,
		SnapshotID:  snapID,
		SnapshotErr: snapErr,
	}
	st.BaseSeq, st.NextSeq = s.ring.positions()
	if s.inputOpen {
		epoch, seen, applied := s.inputEpoch, s.inputSeen, s.inputApplied
		st.InputEpoch = &epoch
		st.InputSeen = &seen
		st.InputApplied = &applied
	}
	st.InputFinal = append(st.InputFinal, stripFinal(s.inputFinal)...)
	s.mu.Unlock()
	h.mu.Lock()
	if through, ok := h.evictedThrough[s.id]; ok {
		t := through
		st.InputFinalEvictedThrough = &t
	}
	h.mu.Unlock()
	h.send(st)
}

// handleStreamClose pauses output relay — never PTY death or ring stop.
func (h *Host) handleStreamClose(f *hcontrol.StreamClose) {
	s := h.findSession(f.SessionID)
	if s == nil {
		return
	}
	s.mu.Lock()
	s.relayOpen = false
	s.mu.Unlock()
}

// handleOutputGrant advances the credit frontier — absolute exclusive,
// monotonic within one stream incarnation.
func (h *Host) handleOutputGrant(f *hcontrol.OutputGrant) {
	s := h.findSession(f.SessionID)
	if s == nil {
		return
	}
	s.mu.Lock()
	if f.GrantUpto > s.grantUpto {
		s.grantUpto = f.GrantUpto
	}
	s.mu.Unlock()
	h.wake()
}

// handleStreamResume re-establishes relay truth: loss detection, optional
// repair capture, ordered pre-frontier replay, then live continuation.
func (h *Host) handleStreamResume(f *hcontrol.StreamResume) error {
	s := h.findSession(f.SessionID)
	if s == nil {
		return nil // central will reconcile through inventory truth
	}
	base, next := s.ring.positions()
	if f.Cursor > next {
		return perrf("stream_resume cursor %d beyond next_seq %d — corruption", f.Cursor, next)
	}

	loss := f.Cursor < base
	wantSnapshot := f.Snapshot || loss

	var repairSeq uint64
	var snapID, snapErr string
	var snapData []byte
	if wantSnapshot {
		// the frontier is the capture's own atomic moment — never a
		// position read apart from the grid, which would let the snapshot
		// absorb output the frontier does not account for (§15)
		var capBase, capNext uint64
		snapID, snapData, capBase, capNext, snapErr = h.captureSnapshotAtomic(s)
		repairSeq = capNext
		// the loss interval must describe the same atomic moment as the
		// repair frontier — eviction may have advanced the ring past the
		// validation read above
		base = capBase
		next = capNext
	}

	// resume truth first. The capture outcome rides stream_state only when
	// no loss frame follows — when loss exists the loss frame is the carrier
	// and duplicating the identity here would double the central checkpoint.
	stateSnap, stateErr := "", ""
	if wantSnapshot && !loss {
		stateSnap, stateErr = snapID, snapErr
	}
	h.sendStreamState(s, stateSnap, stateErr)

	// then the loss frame — before any post-frontier output
	if loss {
		lossFrame := &hcontrol.StreamLoss{
			Envelope:    hcontrol.Envelope{V: 1, Type: hcontrol.TStreamLoss},
			SessionID:   s.id,
			LostFrom:    f.Cursor,
			LostTo:      base - 1,
			BaseSeq:     base,
			NextSeq:     next,
			RepairSeq:   repairSeq,
			SnapshotID:  snapID,
			SnapshotErr: snapErr,
		}
		if err := h.send(lossFrame); err != nil {
			return nil
		}
	}

	s.mu.Lock()
	s.relayOpen = true
	s.relayCursor = f.Cursor
	if s.relayCursor < base {
		s.relayCursor = base // retained pre-frontier bytes start here
	}
	// resume re-establishes credit absolutely, never monotonically: the
	// new incarnation's consumption namespace starts fresh, and central's
	// own high-water discipline upstream is what keeps the frontier honest
	s.grantUpto = f.GrantUpto
	if wantSnapshot && snapErr == "" && snapData != nil {
		s.pendingSnapshot = &pendingSnapshot{atSeq: repairSeq, id: snapID, data: snapData}
	}
	s.mu.Unlock()
	h.wake()
	return nil
}

// handleSnapshotRequest captures a repair snapshot on demand at the
// host-selected frontier — inserted into the ordered stream.
func (h *Host) handleSnapshotRequest(f *hcontrol.SnapshotRequest) {
	s := h.findSession(f.SessionID)
	if s == nil {
		return
	}
	id, data, _, next, errClass := h.captureSnapshotAtomic(s)
	if errClass != "" {
		// honest negative — stream_state carries the failure reason
		st := &hcontrol.StreamState{
			Envelope:    hcontrol.Envelope{V: 1, Type: hcontrol.TStreamState},
			SessionID:   s.id,
			Generation:  h.generation,
			Instance:    h.instance,
			SnapshotErr: errClass,
		}
		st.BaseSeq, st.NextSeq = s.ring.positions()
		h.send(st)
		return
	}
	s.mu.Lock()
	if s.pendingSnapshot == nil || s.pendingSnapshot.atSeq <= next {
		s.pendingSnapshot = &pendingSnapshot{atSeq: next, id: id, data: data}
	}
	s.mu.Unlock()
	h.wake()
}

// handleRetire begins the drain: no new sessions, exit after the last
// exit — never a forced kill.
func (h *Host) handleRetire() {
	h.mu.Lock()
	h.retiring = true
	h.mu.Unlock()
	h.send(&hcontrol.HostStatus{
		Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.THostStatus},
		Generation: h.generation,
		Instance:   h.instance,
		BootID:     h.bootID,
		Build:      h.build,
		ProtoMin:   hcontrol.ProtoMin,
		ProtoMax:   hcontrol.ProtoMax,
		Lifecycle:  hcontrol.LifecycleRetiring,
		Reason:     "retire_when_empty received",
		TimeMS:     time.Now().UnixMilli(),
	})
	h.wake()
}
