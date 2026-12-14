// Ref: .teos/sections/15-remote-node-daemon.md (Input application truth)
// Input positions are exact: inside one epoch sequence numbers are
// contiguous on the ordered transport, applied means written to the PTY
// master, and a transport boundary finalizes the old epoch instead of
// replaying or skipping inside it.
package ptyhost

import (
	"github.com/creack/pty"
	"os"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

// handleInput validates and applies one binary input frame. Stale epochs
// are discarded — never late-written; future epochs or sequence holes are
// host-protocol corruption because the ordered transport cannot produce
// them honestly.
func (h *Host) handleInput(hdr *hcontrol.BinaryHeader, data []byte) error {
	s := h.findSession(hdr.SessionID)
	if s == nil {
		return nil // input for a dead/unknown session drops silently
	}
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return nil
	}
	if !s.inputOpen {
		// no open epoch — finalized and awaiting reset; control sending
		// input now is either stale (discard) or corrupt (future epoch)
		if hdr.Epoch <= s.inputEpoch {
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		return perrf("input for future epoch %d without input_reset boundary", hdr.Epoch)
	}
	if hdr.Epoch < s.inputEpoch {
		s.mu.Unlock()
		return nil // stale epoch — never late-written
	}
	if hdr.Epoch > s.inputEpoch {
		s.mu.Unlock()
		return perrf("input epoch %d ahead of open epoch %d without reset", hdr.Epoch, s.inputEpoch)
	}
	if hdr.Seq != s.inputSeen+1 {
		exp := s.inputSeen + 1
		s.mu.Unlock()
		return perrf("input seq %d out of order — expected %d (no holes inside an epoch)", hdr.Seq, exp)
	}
	s.inputSeen = hdr.Seq
	s.mu.Unlock()

	if len(data) == 0 {
		return perrf("empty input payload at epoch %d seq %d", hdr.Epoch, hdr.Seq)
	}
	if len(data) > h.cfg.StreamChunkBytes() {
		return perrf("input chunk %d bytes exceeds stream chunk cap", len(data))
	}

	// synchronous application: positions advance only after the bytes are
	// written to the master — acceptance is the honest host boundary
	if !s.applyInput(data) {
		// write failure means the PTY is dying — positions stall honestly
		// rather than pretending application; exit truth follows
		return nil
	}
	s.mu.Lock()
	s.inputApplied = hdr.Seq
	epoch := s.inputEpoch
	s.mu.Unlock()
	h.send(&hcontrol.InputAck{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TInputAck},
		SessionID: s.id,
		Epoch:     epoch,
		Applied:   hdr.Seq,
	})
	return nil
}

// handleInputReset finalizes the prior epoch under the central conn_id
// boundary and opens the reconciled epoch. Epoch regression or reuse is a
// host-protocol error.
func (h *Host) handleInputReset(f *hcontrol.InputReset) error {
	s := h.findSession(f.SessionID)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if f.InputEpoch <= s.inputEpoch && s.inputEpoch != 0 {
		s.mu.Unlock()
		return perrf("input_reset epoch %d not ahead of current %d — regression/reuse", f.InputEpoch, s.inputEpoch)
	}
	for _, fin := range s.inputFinal {
		if f.InputEpoch <= fin.Epoch {
			s.mu.Unlock()
			return perrf("input_reset epoch %d reuses finalized epoch %d", f.InputEpoch, fin.Epoch)
		}
	}
	s.mu.Unlock()

	if finalized, _ := s.finalizeEpoch(h.nextFinalOrder()); finalized {
		h.persistInputFinal(s)
	}
	s.mu.Lock()
	s.inputOpen = true
	s.inputEpoch = f.InputEpoch
	s.inputSeen = 0
	s.inputApplied = 0
	s.mu.Unlock()
	return nil
}

// handleInputFinalAck drops finalized evidence — the only message that
// lets the host forget it. Eviction markers are evidence too: once central
// has durably incorporated positions through an epoch at or beyond the
// marker, the coarse uncertainty is incorporated and the marker drops.
func (h *Host) handleInputFinalAck(f *hcontrol.InputFinalAck) {
	s := h.findSession(f.SessionID)
	if s == nil {
		return
	}
	s.ackInputFinal(f.ThroughEpoch)
	h.mu.Lock()
	if h.evictedThrough[f.SessionID] != 0 && f.ThroughEpoch >= h.evictedThrough[f.SessionID] {
		delete(h.evictedThrough, f.SessionID)
	}
	h.mu.Unlock()
	h.persistInputFinal(s)
}

// nextFinalOrder allocates the host-local finalization sequence —
// persisted in the evidence so eviction ordering survives restarts.
func (h *Host) nextFinalOrder() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.finalOrder++
	return h.finalOrder
}

// persistInputFinal writes the bounded finalized-epoch evidence. The cap
// is enforced, not merely detected: entries evict oldest-in-finalization-
// order first across the whole host, never markerless — the highest
// evicted epoch per session is recorded and the overflow degrades host
// health honestly rather than pretending exact positions survived.
func (h *Host) persistInputFinal(s *hostSession) {
	ev, err := h.meta.readInputFinal()
	if err != nil || ev == nil {
		ev = &inputFinalEvidence{Sessions: map[string][]orderedFinal{}}
	}
	if ev.Sessions == nil {
		ev.Sessions = map[string][]orderedFinal{}
	}
	// refresh this session's exact entries from memory
	h.mu.Lock()
	ev.NextOrder = h.finalOrder + 1
	h.mu.Unlock()
	s.mu.Lock()
	finals := append([]orderedFinal(nil), s.inputFinal...)
	s.mu.Unlock()
	if len(finals) == 0 {
		delete(ev.Sessions, s.id)
	} else {
		ev.Sessions[s.id] = finals
	}

	// markers rebuild from authoritative in-memory truth — eviction creates
	// them, acknowledgment alone drops them
	h.mu.Lock()
	if len(h.evictedThrough) == 0 {
		ev.Evicted = nil
	} else {
		ev.Evicted = map[string]uint64{}
		for id, through := range h.evictedThrough {
			ev.Evicted[id] = through
		}
	}
	h.mu.Unlock()

	// bounded eviction: oldest finalization order first, host-wide
	for evictCount(ev) > h.cfg.InputFinalMax {
		victim, idx, ok := evictOldest(ev)
		if !ok {
			break
		}
		entry := ev.Sessions[victim][idx]
		ev.Sessions[victim] = append(ev.Sessions[victim][:idx], ev.Sessions[victim][idx+1:]...)
		if len(ev.Sessions[victim]) == 0 {
			delete(ev.Sessions, victim)
		}
		if ev.Evicted == nil {
			ev.Evicted = map[string]uint64{}
		}
		if entry.Epoch > ev.Evicted[victim] {
			ev.Evicted[victim] = entry.Epoch
		}
		h.mu.Lock()
		if h.evictedThrough == nil {
			h.evictedThrough = map[string]uint64{}
		}
		if entry.Epoch > h.evictedThrough[victim] {
			h.evictedThrough[victim] = entry.Epoch
		}
		h.mu.Unlock()
		ev.Overflow = true
		// the in-memory list drops the same evidence — eviction is real,
		// not a file-only illusion that the next rewrite resurrects
		if sess := h.findSession(victim); sess != nil {
			sess.mu.Lock()
			kept := sess.inputFinal[:0]
			for _, f := range sess.inputFinal {
				if f.Epoch != entry.Epoch {
					kept = append(kept, f)
				}
			}
			sess.inputFinal = kept
			sess.mu.Unlock()
		}
	}
	if ev.Overflow {
		h.mu.Lock()
		h.inputFinalOverflow = true
		h.mu.Unlock()
	}
	if err := h.meta.writeInputFinal(ev); err != nil {
		h.log.Error("input-final persistence failed", "err", err)
		h.mu.Lock()
		h.metadataLoss = true
		h.mu.Unlock()
	}
}

func evictCount(ev *inputFinalEvidence) int {
	total := len(ev.Evicted) // markers count toward the same cap
	for _, list := range ev.Sessions {
		total += len(list)
	}
	return total
}

func evictOldest(ev *inputFinalEvidence) (session string, idx int, ok bool) {
	var best uint64
	for id, list := range ev.Sessions {
		for i, f := range list {
			if !ok || f.Order < best {
				best = f.Order
				session, idx, ok = id, i, true
			}
		}
	}
	return session, idx, ok
}

// onDisconnect is the transport finalization boundary: every open epoch
// quiesces into exact terminal positions, relays pause without losing
// ring truth, and the evidence persists before reconnection.
func (h *Host) onDisconnect() {
	h.mu.Lock()
	sessions := make([]*hostSession, 0, len(h.sessions))
	for _, s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.mu.Unlock()
	for _, s := range sessions {
		if finalized, _ := s.finalizeEpoch(h.nextFinalOrder()); finalized {
			h.persistInputFinal(s)
		}
		s.mu.Lock()
		s.relayOpen = false
		s.mu.Unlock()
	}
}

// small platform helpers -------------------------------------------------

func setWinsize(f *os.File, cols, rows int) error {
	return pty.Setsize(f, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}
