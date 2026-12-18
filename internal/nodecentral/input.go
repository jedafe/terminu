// Browser input forwarding: epoch/seq assignment, window discipline, and
// backpressure truth. Input never invents delivery — an offline channel
// means the bytes were NOT sent and the client hears backpressure, never
// silent acceptance.
package nodecentral

import (
	"context"
	"errors"
	"time"

	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// InputOutcome is the honest per-keystroke truth the browser surface
// renders — wire reasons are the registered closed vocabulary.
type InputOutcome string

const (
	InputSent       InputOutcome = ""
	InputWindowFull InputOutcome = "window_full"
	InputOffline    InputOutcome = "node_offline"
	InputNoEpoch    InputOutcome = "no_open_epoch"
)

// ForwardInput assigns the epoch/seq position and writes the input frame
// toward the owning node. Window/backpressure checks happen before send;
// a frame that cannot be written is never counted as in-flight.
func (m *Manager) ForwardInput(sessionID string, payload []byte) InputOutcome {
	mir := m.MirrorFor(sessionID)
	if mir == nil {
		return InputOffline
	}
	// the full forward is one critical section per mirror: assignment
	// order must equal write order exactly, because the node rejects
	// holes and out-of-order positions inside an epoch as protocol
	// errors — concurrent tabs forwarding to one session otherwise
	// invert write order or rewind positions other goroutines already
	// consumed, both channel-fatal. Keystroke-rate serialization here is
	// cheap; correctness is not negotiable.
	mir.inputFwdMu.Lock()
	defer mir.inputFwdMu.Unlock()
	if len(payload) == 0 {
		return InputSent // nothing to deliver — an empty write is never a frame
	}
	// §15: central segments browser input into sequenced frames within
	// the host's chunk cap — the browser's websocket message is never the
	// wire frame size, and oversize payloads are a connection-fatal
	// protocol error at the host rather than an input the operator can
	// trust. Acceptance is all-or-nothing across the whole segmentation:
	// a partially-accepted paste is a garbled line the operator cannot
	// reason about, while honest backpressure says exactly what happened.
	chunkCap := m.cfg.NodeStreamChunkKB * 1024
	if chunkCap <= 0 {
		chunkCap = 16 * 1024
	}
	frames := (len(payload) + chunkCap - 1) / chunkCap
	if !mir.inputWindowHas(m.cfg.NodeInputWindowFrames, frames) {
		return InputWindowFull
	}
	ch := m.onlineChannel(mir.NodeID)
	if ch == nil {
		return InputOffline
	}
	for off := 0; off < len(payload); off += chunkCap {
		end := off + chunkCap
		if end > len(payload) {
			end = len(payload)
		}
		epoch, seq, err := mir.nextInputSeq()
		if err != nil {
			if errors.Is(err, ErrMirrorClosed) {
				return InputOffline
			}
			return InputNoEpoch
		}
		fail := func() InputOutcome {
			// rewind is safe exactly because the critical section excludes
			// interleaving — no other goroutine can have consumed positions.
			// Chunks already written keep their positions: they are real
			// send-truth, and the epoch-finalization machinery owns the
			// uncertainty truth for exactly this mid-run channel death.
			mir.inputUnsent()
			mir.rewindInputSeq()
			return InputOffline
		}
		// in-flight accounting precedes the write inside the section — an
		// ack can never arrive before the frame exists, so increment-first
		// makes the window arithmetic exact rather than racy
		mir.inputSent()
		// high-water durability precedes the write: a crash after the frame
		// left but before persistence must not undercount positions the node
		// may have received — overcounting degrades to honest uncertainty,
		// undercounting would lie. The update itself is max-semantics, so
		// even persistence reordering can never regress the durable truth.
		if err := m.q.UpdateSessionInputHighwater(context.Background(),
			gen.UpdateSessionInputHighwaterParams{InputHighwater: int64(seq), ID: sessionID}); err != nil {
			return fail()
		}
		hdr := &ncontrol.BinaryHeader{
			V: 1, Type: ncontrol.BInput,
			SessionID: sessionID, Seq: seq, Epoch: epoch,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = ch.writeInput(ctx, hdr, payload[off:end])
		cancel()
		if err != nil {
			return fail()
		}
	}
	return InputSent
}

// DispatchResize forwards operator resize intent to the owning node —
// applied truth returns asynchronously through stream_state.
func (m *Manager) DispatchResize(sessionID string, cols, rows int) error {
	mir := m.MirrorFor(sessionID)
	if mir == nil {
		return errors.New("no mirror")
	}
	mir.SetDesiredDimensions(cols, rows)
	ch := m.onlineChannel(mir.NodeID)
	if ch == nil {
		return ErrChannelOffline
	}
	return ch.writeControl(context.Background(), &ncontrol.Resize{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TResize},
		SessionID: sessionID,
		Cols:      cols,
		Rows:      rows,
	})
}

// DispatchScan forwards a view-open scan trigger to the owning node —
// the host gate then evaluates with trigger on_demand. Offline is not an
// error worth surfacing: the scan is advisory, and the next reconnect's
// reconcile refresh re-evaluates regardless.
func (m *Manager) DispatchScan(sessionID, reason string) {
	mir := m.MirrorFor(sessionID)
	if mir == nil {
		return
	}
	ch := m.onlineChannel(mir.NodeID)
	if ch == nil {
		return
	}
	_ = ch.writeControl(context.Background(), &ncontrol.ScanRequest{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TScanRequest},
		SessionID: sessionID,
		Reason:    reason,
	})
}
