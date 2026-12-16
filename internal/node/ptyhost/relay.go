// Ref: .teos/sections/15-remote-node-daemon.md (Output stream truth)
// The output relay scheduler: one writer ordering for output bytes,
// snapshots, loss frames, and exit truth. Credit is the absolute-exclusive
// grant_upto frontier; a straddling chunk is truncated at the frontier;
// lack of credit never blocks or kills the PTY — overflow follows the
// explicit loss contract. Exit truth is never reordered ahead of
// admissible final output.
package ptyhost

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/screen"
)

// pendingSnapshot is one capture insertion point: the frame must reach the
// wire after the last pre-frontier byte and before any output at or after
// the frontier.
type pendingSnapshot struct {
	atSeq uint64
	id    string
	data  []byte // gzip-compressed screen-grid.v1
}

// wake nudges the relay scheduler — non-blocking, coalescing is fine
// because the scheduler re-reads all state.
func (h *Host) wake() {
	select {
	case h.nudge <- struct{}{}:
	default:
	}
}

// relayLoop is the single ordered output writer for every session.
func (h *Host) relayLoop() {
	for {
		select {
		case <-h.exitNow:
			return
		case <-h.nudge:
		case <-time.After(50 * time.Millisecond):
		}
		h.pumpOnce()
	}
}

// pumpOnce services every session once. Ordering invariants per session:
// pre-frontier bytes → snapshot → post-frontier bytes → exit (only when
// no admissible bytes remain).
func (h *Host) pumpOnce() {
	conn := h.currentConn()
	if conn == nil {
		// disconnected: no wire progress possible, but the retire drain
		// still completes — tombstones are already durable evidence
		h.checkRetireDrain()
		return
	}
	h.mu.Lock()
	sessions := make([]*hostSession, 0, len(h.sessions))
	for _, s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.mu.Unlock()

	// round-robin passes until a full pass makes no progress — one
	// flooding session must not starve the others
	for pass := 0; pass < 64; pass++ {
		progress := false
		for _, s := range sessions {
			if h.pumpSession(conn, s) {
				progress = true
			}
		}
		if !progress {
			break
		}
	}
	h.checkRetireDrain()
}

// pumpSession advances one session's output relay within credit,
// reporting whether it made progress. Exit truth is handled even when the
// byte relay is closed — stream_close is mirror flow control, never a
// block on lifecycle truth.
func (h *Host) pumpSession(conn *hcontrol.Conn, s *hostSession) (progress bool) {
	chunkCap := h.cfg.StreamChunkBytes()
	for steps := 0; steps < 32; steps++ {
		s.mu.Lock()
		open := s.relayOpen
		cursor := s.relayCursor
		grant := s.grantUpto
		exited := s.exited
		exitSent := s.exitSent
		pend := s.pendingSnapshot
		s.mu.Unlock()

		base, next := s.ring.positions()
		// the sendable window: [cursor, min(next, grant))
		limit := next
		if grant < limit {
			limit = grant
		}

		// snapshot insertion: on an open relay it emits exactly at the
		// frontier, after the last pre-frontier byte and before any output
		// at or after it; on a closed relay no bytes can flow past the
		// frontier, so direct emission is honest ordering — an explicit
		// capture request must be answered regardless of mirror state
		if pend != nil && ((open && cursor >= pend.atSeq) || !open) {
			hdr := &hcontrol.BinaryHeader{
				V: 1, Type: hcontrol.BSnapshot, SessionID: s.id,
				Seq:        pend.atSeq,
				SnapshotID: pend.id,
				Purpose:    hcontrol.PurposeRepair,
				Encoding:   hcontrol.EncodingGridGzip,
			}
			if err := h.sendBinary(hdr, pend.data); err != nil {
				return progress
			}
			s.mu.Lock()
			s.pendingSnapshot = nil
			s.mu.Unlock()
			progress = true
			continue
		}

		if open {
			// bytes: never cross a pending snapshot frontier or credit
			byteLimit := limit
			if pend != nil && pend.atSeq < byteLimit {
				byteLimit = pend.atSeq
			}
			if cursor < byteLimit {
				if cursor < base {
					// the cursor fell behind the ring on a LIVE relay.
					// Closing the relay and waiting for a resume nothing
					// sends is the silent freeze the contract forbids —
					// within one healthy incarnation the loss would never
					// surface and the frozen mirror would be
					// indistinguishable from an idle terminal. The loss
					// is explicit here instead: exact interval by
					// transport ordering, frontier checkpoint, then the
					// relay continues — §15's "explicit rather than
					// silent" for the backpressure geometry.
					if h.emitOverrunLoss(s, cursor) {
						progress = true
						continue
					}
					return progress
				}
				take := int(byteLimit - cursor)
				if take > chunkCap {
					take = chunkCap
				}
				out, avail := s.ring.read(cursor, take)
				if !avail {
					// positions raced eviction between the read above —
					// same overrun, same explicit contract
					if h.emitOverrunLoss(s, cursor) {
						progress = true
						continue
					}
					return progress
				}
				if len(out) > 0 {
					hdr := &hcontrol.BinaryHeader{
						V: 1, Type: hcontrol.BOutput, SessionID: s.id, Seq: cursor,
					}
					if err := h.sendBinary(hdr, out); err != nil {
						return progress
					}
					s.mu.Lock()
					s.relayCursor += uint64(len(out))
					s.mu.Unlock()
					progress = true
					continue
				}
			}
		}

		// nothing more admissible right now — exit may follow only here,
		// never ahead of bytes central was entitled to receive
		if exited && !exitSent {
			if h.emitExit(conn, s) {
				progress = true
				continue
			}
		}
		return progress
	}
	return progress
}

// emitOverrunLoss surfaces ring eviction over a live relay cursor as
// explicit loss plus a frontier checkpoint, then repositions the relay
// to continue from the frontier. The interval is exact by transport
// ordering: every byte below the cursor is already on the ordered wire
// ahead of this frame, so central's consumption position equals the
// cursor when the loss is processed (in-transit drops are corruption-
// fatal independently). Bytes in the loss interval are evicted and
// unrecoverable; bytes between the ring base and the repair frontier are
// checkpoint-covered by the snapshot — never re-sent, since post-repair
// central must not apply pre-frontier output regardless. On capture
// failure the same frame carries the stable snapshot error and central
// performs its explicit unknown-screen reset; the relay continues either
// way — loss is a discontinuity in truth, never a freeze.
func (h *Host) emitOverrunLoss(s *hostSession, cursor uint64) bool {
	snapID, snapData, base, next, snapErr := h.captureSnapshotAtomic(s)
	if cursor >= base {
		// eviction never actually overtook the cursor — the positions
		// raced ahead between detection and capture; nothing is lost,
		// the ordinary relay continues untouched
		return false
	}
	loss := &hcontrol.StreamLoss{
		Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.TStreamLoss},
		SessionID:  s.id,
		LostFrom:   cursor,
		LostTo:     base - 1,
		BaseSeq:    base,
		NextSeq:    next,
		RepairSeq:  next,
		SnapshotID: snapID,
	}
	if snapErr != "" {
		loss.SnapshotErr = snapErr
	}
	if err := h.send(loss); err != nil {
		return false // dead incarnation — resume owns the loss truth again
	}
	s.mu.Lock()
	s.relayCursor = next
	if snapErr == "" && snapData != nil {
		s.pendingSnapshot = &pendingSnapshot{atSeq: next, id: snapID, data: snapData}
	}
	s.mu.Unlock()
	return true
}

// emitExit writes the ordered exit frame after the final admissible bytes.
func (h *Host) emitExit(conn *hcontrol.Conn, s *hostSession) bool {
	s.mu.Lock()
	if s.exitSent || !s.exited {
		s.mu.Unlock()
		return false
	}
	frame := &hcontrol.Exit{
		Envelope:    hcontrol.Envelope{V: 1, Type: hcontrol.TExit},
		SessionID:   s.id,
		Outcome:     s.outcome,
		CodePresent: s.codePresent,
		ExitTimeMS:  s.exitTimeMS,
	}
	if s.codePresent {
		c := s.code
		frame.Code = &c
	}
	frame.BaseSeq, frame.NextSeq = s.ring.positions()
	s.exitSent = true
	s.mu.Unlock()
	if err := h.send(frame); err != nil {
		s.mu.Lock()
		s.exitSent = false
		s.mu.Unlock()
		return false
	}
	return true
}

// checkRetireDrain exits the process once a retiring host's last session
// has its exit truth on the wire. It does not kill sessions to retire.
func (h *Host) checkRetireDrain() {
	h.mu.Lock()
	if !h.retiring {
		h.mu.Unlock()
		return
	}
	connected := h.currentConn() != nil
	drained := true
	for _, s := range h.sessions {
		s.mu.Lock()
		ex, sent := s.exited, s.exitSent
		s.mu.Unlock()
		// while connected the exit frame must reach the wire first;
		// disconnected, the persisted tombstone is already honest evidence
		// and the process is not kept alive as a scrollback cache
		if !ex || (connected && !sent) {
			drained = false
		}
	}
	h.mu.Unlock()
	if drained {
		// the retirement marker is control's post-restart classification
		// evidence: a drained host exiting by design must never read as
		// dead_crashed. Tombstones are already durable — the marker is
		// the last write before the process leaves.
		h.writeRetiredMarker()
		select {
		case <-h.exitNow:
		default:
			close(h.exitNow)
		}
	}
}

// snapshot capture machinery ------------------------------------------------

// newSnapshotID mints a host-local random repair token — never a
// byte-sequence derivative, never an authorization secret.
func newSnapshotID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "snap_0000000000000000"
	}
	return "snap_" + hex.EncodeToString(b)
}

// encodeSnapshot encodes one captured grid within the caps — failure is
// the honest negative reason, never silent omission.
func (h *Host) encodeSnapshot(snap screen.Snapshot) (id string, compressed []byte, errClass string) {
	payload, cls := encodeCapture(snap, h.cfg.SnapshotMaxBytes())
	if cls != "" {
		return "", nil, cls
	}
	z, err := gridv1.Compress(payload)
	if err != nil {
		return "", nil, SnapErrCaptureFailed
	}
	// the compressed frame must fit the frame cap as well
	if zlen := len(z) + 1024; zlen > h.cfg.MaxFrameBytes() {
		return "", nil, SnapErrOversize
	}
	return newSnapshotID(), z, ""
}

// captureSnapshotAtomic captures the grid and the exact ring frontier it
// describes under the read pump's write serialization — §15's atomicity
// requirement: "the captured grid and seq describe one exact output
// position, never a screen sample assembled while unaccounted output was
// mutating it." base/next travel with the capture so every consumer —
// repair frontier, loss interval — is the same atomic moment. Failure
// still returns the frontier truth: the positions are exact regardless
// of the encode outcome.
func (h *Host) captureSnapshotAtomic(s *hostSession) (id string, compressed []byte, base, next uint64, errClass string) {
	s.ioMu.Lock()
	snap := s.scr.Capture()
	base, next = s.ring.positions()
	s.ioMu.Unlock()
	id, compressed, errClass = h.encodeSnapshot(snap)
	return id, compressed, base, next, errClass
}
