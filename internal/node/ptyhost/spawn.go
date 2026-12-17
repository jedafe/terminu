// Ref: .teos/sections/15-remote-node-daemon.md (Session spawn and
// execution envelope) — idempotent spawn with durable acceptance evidence
// written before PTY creation; failure carries a stable error class and
// no invented exit code.
package ptyhost

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/screen"
)

// handleSpawn executes or idempotently answers one spawn intent.
func (h *Host) handleSpawn(sp *hcontrol.Spawn) {
	result := &hcontrol.SpawnResult{
		Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.TSpawnResult},
		OpID:       sp.OpID,
		SessionID:  sp.SessionID,
		Generation: h.generation,
		Instance:   h.instance,
	}

	h.mu.Lock()
	if h.retiring {
		h.mu.Unlock()
		result.Outcome = hcontrol.Failed
		result.ErrorClass = "generation_unavailable"
		h.send(result)
		return
	}
	existing, live := h.sessions[sp.SessionID]
	h.mu.Unlock()

	digest := spawnDigest(sp)
	if live {
		// idempotent retry: same parameters return the original truth,
		// never a second process; different parameters are a conflict
		existing.mu.Lock()
		sameDigest := existing.digest == digest
		exited := existing.exited
		existing.mu.Unlock()
		result.Outcome = hcontrol.Failed
		if sameDigest && !exited {
			result.Outcome = hcontrol.Spawned
		} else {
			result.ErrorClass = "conflict"
		}
		h.send(result)
		return
	}
	// terminal acceptance evidence also bars a second process — an exited
	// or failed session ID is never resurrected by resend. Corrupt or
	// unreadable evidence cannot prove non-acceptance: the spawn fails as
	// honest metadata failure rather than risking a duplicate process.
	accepts, corrupt, rerr := h.meta.readSpawnAcceptances()
	if rerr != nil || len(corrupt) > 0 {
		h.mu.Lock()
		h.metadataLoss = true
		h.mu.Unlock()
	}
	if rerr != nil || corrupt[sp.SessionID] {
		result.Outcome = hcontrol.Failed
		result.ErrorClass = "metadata_failure"
		h.send(result)
		return
	}
	if a, ok := accepts[sp.SessionID]; ok {
		result.Outcome = hcontrol.Failed
		if a.Digest == digest && a.State == "failed" {
			result.ErrorClass = a.ErrorClass
			if result.ErrorClass == "" {
				result.ErrorClass = "exec_failed"
			}
		} else {
			result.ErrorClass = "conflict"
		}
		h.send(result)
		return
	}

	// durable acceptance evidence BEFORE PTY creation — if that write
	// fails, spawn fails before mutation
	acc := &spawnAcceptance{SessionID: sp.SessionID, Digest: digest, State: "in_flight"}
	if err := h.meta.writeSpawnAcceptance(acc); err != nil {
		h.log.Error("spawn acceptance persistence failed", "session", sp.SessionID, "err", err)
		result.Outcome = hcontrol.Failed
		result.ErrorClass = "metadata_failure"
		h.send(result)
		return
	}

	fail := func(class string) {
		acc.State = "failed"
		acc.ErrorClass = class
		if err := h.meta.writeSpawnAcceptance(acc); err != nil {
			h.mu.Lock()
			h.metadataLoss = true
			h.mu.Unlock()
		}
		result.Outcome = hcontrol.Failed
		result.ErrorClass = class
		h.send(result)
	}

	plan, planErr := planSpawn(sp)
	if planErr != "" {
		// unreachable by construction: the codec rejects malformed spawn
		// frames before dispatch. If it is ever reached the host state is
		// corrupt — exec failure is the honest closest class.
		fail("exec_failed")
		return
	}
	cmd, ptmx, execErr := execPlan(plan)
	if execErr != "" {
		fail(execErr)
		return
	}

	ringCap := h.cfg.SessionBufferBytes()
	if sp.Output.BufferKB > 0 && sp.Output.BufferKB*1024 < ringCap {
		ringCap = sp.Output.BufferKB * 1024
	}
	s := &hostSession{
		id:          sp.SessionID,
		digest:      digest,
		cmd:         cmd,
		ptmx:        ptmx,
		ring:        newByteRing(ringCap),
		scr:         screen.New(plan.cols, plan.rows, h.cfg.ScreenScrollbackRow),
		cols:        plan.cols,
		rows:        plan.rows,
		inputOpen:   true,
		inputEpoch:  sp.InputEpoch,
		relayOpen:   true,
		relayCursor: sp.Output.Cursor,
		grantUpto:   sp.Output.GrantUpto,
		readDone:    make(chan struct{}),
	}
	h.mu.Lock()
	h.sessions[s.id] = s
	h.mu.Unlock()
	acc.State = "live"
	if err := h.meta.writeSpawnAcceptance(acc); err != nil {
		h.mu.Lock()
		h.metadataLoss = true
		h.mu.Unlock()
	}

	// detection wiring precedes the read pump: the gate assignment must
	// happen-before readLoop starts, since the pump consults it per frame
	// — the trigger gate owns scan authorization with the
	// central-propagated policy (§15 node-local detection)
	h.startGate(s, sp.Detection.QuiescenceMS, sp.Detection.ScanBottomRows)
	go h.readLoop(s)
	go h.waitLoop(s, cmd)

	result.Outcome = hcontrol.Spawned
	h.send(result)
	h.wake()
}

// readLoop owns the PTY master read side: bytes land in the ring and the
// screen model, never in journals or disk metadata. EOF closes readDone —
// the ring holds the exact final truth.
func (h *Host) readLoop(s *hostSession) {
	defer close(s.readDone)
	buf := make([]byte, 16384)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			s.ioMu.Lock()
			s.ring.append(chunk)
			s.scr.Write(chunk)
			s.ioMu.Unlock()
			// the trigger gate is the only authorized detection time —
			// frame notification is O(1), never a scan
			if s.gt != nil {
				s.gt.NotifyFrame()
			}
			h.wake()
		}
		if err != nil {
			return
		}
	}
}

// waitLoop owns exit truth: outcome, code presence/value, tombstone
// persistence before the relay scheduler may emit the exit frame.
func (h *Host) waitLoop(s *hostSession, cmd *exec.Cmd) {
	err := cmd.Wait()
	code := 0
	codePresent := true
	if ee := exitErr(err); ee != nil {
		code = *ee
	} else if err != nil {
		// non-exit wait failure — no honest code exists
		codePresent = false
	}
	<-s.readDone
	s.mu.Lock()
	outcome := hcontrol.OutcomeExit
	if s.terminating {
		outcome = hcontrol.OutcomeTerminated
	}
	s.mu.Unlock()
	// Persist-then-publish, strictly in that order: recordExit flips
	// s.exited, which the relay scheduler may observe through ANY wake —
	// unrelated output, another session's events — not just the one
	// below. Publishing the exit before its tombstone is durable inverts
	// the evidence contract: central would believe exit truth is
	// recoverable while a crash in the gap leaves nothing to recover.
	// The timestamp is one event time shared by tombstone and exit frame;
	// ring positions are final here because readDone already closed.
	exitMS := time.Now().UnixMilli()
	tomb := &hcontrol.Tombstone{
		SessionID:   s.id,
		Generation:  h.generation,
		Instance:    h.instance,
		Outcome:     outcome,
		CodePresent: codePresent,
		ExitTimeMS:  exitMS,
	}
	if codePresent {
		c := code
		tomb.Code = &c
	}
	tomb.BaseSeq, tomb.NextSeq = s.ring.positions()
	if err := h.meta.writeTombstone(tomb); err != nil {
		h.log.Error("tombstone persistence failed", "session", s.id, "err", err)
		h.mu.Lock()
		h.metadataLoss = true
		h.mu.Unlock()
	}
	h.enforceTombstoneCap()
	s.recordExit(outcome, codePresent, code, exitMS)
	h.wake()
}

// exitErr extracts the conventional shell-visible exit status — Go reports
// signal death as -1 because the kernel wait status has no numeric exit
// code; operators get 128+signal, matching what real shells report.
func exitErr(err error) *int {
	if err == nil {
		z := 0
		return &z
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := ee.ExitCode()
		if code < 0 {
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			}
		}
		return &code
	}
	return nil
}

// enforceTombstoneCap evicts the oldest acknowledged-or-expired tombstones
// beyond the catalogued cap; eviction before acknowledgment is explicit
// truth-loss evidence, never silent death/life assignment.
func (h *Host) enforceTombstoneCap() {
	tombs, corrupt, err := h.meta.readTombstones()
	if err != nil {
		return
	}
	if corrupt {
		h.mu.Lock()
		h.metadataLoss = true
		h.mu.Unlock()
	}
	ttl := time.Duration(h.cfg.ExitTombstoneTTLH) * time.Hour
	now := time.Now().UnixMilli()
	overflow := false
	kept := tombs[:0]
	// oldest first eviction: expired first, then count-bound
	for len(tombs) > h.cfg.ExitTombstoneMax {
		overflow = true
		oldest := 0
		for i, t := range tombs {
			if t.ExitTimeMS < tombs[oldest].ExitTimeMS {
				oldest = i
			}
		}
		h.deleteTombstone(tombs[oldest].SessionID)
		tombs = append(tombs[:oldest], tombs[oldest+1:]...)
	}
	for _, t := range tombs {
		if now-t.ExitTimeMS > ttl.Milliseconds() {
			overflow = true
			h.deleteTombstone(t.SessionID)
			continue
		}
		kept = append(kept, t)
	}
	if overflow {
		h.mu.Lock()
		h.tombstoneOverflow = true
		h.mu.Unlock()
	}
}

func (h *Host) deleteTombstone(sessionID string) {
	_ = removeFile(h.meta.dir, "tombstones", sessionID+".json")
}

func removeFile(parts ...string) error {
	return os.Remove(filepath.Join(parts...))
}
