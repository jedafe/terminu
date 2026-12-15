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
	if !mir.inputWindowOpen(m.cfg.NodeInputWindowFrames) {
		return InputWindowFull
	}
	epoch, seq, err := mir.nextInputSeq()
	if err != nil {
		if errors.Is(err, ErrMirrorClosed) {
			return InputOffline
		}
		return InputNoEpoch
	}
	ch := m.onlineChannel(mir.NodeID)
	if ch == nil {
		// rewind the position — unsent input never consumes seq truth
		mir.rewindInputSeq()
		return InputOffline
	}
	// high-water durability precedes the write: a crash after the frame
	// left but before persistence must not undercount positions the node
	// may have received — overcounting degrades to honest uncertainty,
	// undercounting would lie
	if err := m.q.UpdateSessionInputHighwater(context.Background(),
		gen.UpdateSessionInputHighwaterParams{InputHighwater: int64(seq), ID: sessionID}); err != nil {
		mir.rewindInputSeq()
		return InputOffline
	}
	hdr := &ncontrol.BinaryHeader{
		V: 1, Type: ncontrol.BInput,
		SessionID: sessionID, Seq: seq, Epoch: epoch,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := ch.writeInput(ctx, hdr, payload); err != nil {
		mir.rewindInputSeq()
		return InputOffline
	}
	mir.inputSent()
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
