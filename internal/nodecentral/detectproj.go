// Ref: .teos/sections/15-remote-node-daemon.md (Node-local detection —
// central consumption). Central projects node-evaluated detection into
// the same operator surfaces local detection feeds: durable session state
// with the absorbing-terminal guard, agent.state broadcast, alert edges,
// and per-session state/prompt socket frames. The mirror owns the
// projection state because it is the session's central projection object.
package nodecentral

import (
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
)

// StateUpdate mirrors the session package's detection feed shape — a
// deduped transition with its match content. Kept structurally identical
// so the browser socket renders node and local sessions through one path.
type StateUpdate struct {
	State domain.SessionState
	Match *adapter.StateMatch
	At    time.Time
}

// detection projection state — central-side dedup and alert edge truth.
type detProjection struct {
	lastKey   string
	prevState domain.SessionState
	havePrev  bool
	lastUp    StateUpdate
	haveUp    bool

	// operator-surface truth for the needs-you registry
	process   string
	tool      string
	pinStatus string

	// alert re-arm bookkeeping — the same once-per-wait-episode discipline
	// local detection applies: redraw flaps can't respawn rows
	waitAlertedAt time.Time
	unwaitSince   time.Time
}

// --- mirror state surface ---

// SubscribeState registers one session-socket feed of deduped detection
// transitions — the same coalescing newest-wins semantics as local
// sessions: detection state is a current-value surface.
func (m *Mirror) SubscribeState() (<-chan StateUpdate, func()) {
	ch := make(chan StateUpdate, 1)
	m.mu.Lock()
	if m.stateSubs == nil {
		m.stateSubs = make(map[chan StateUpdate]struct{})
	}
	m.stateSubs[ch] = struct{}{}
	m.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.stateSubs, ch)
			m.mu.Unlock()
			close(ch)
		})
	}
	return ch, unsubscribe
}

// CurrentState resyncs a late attach to the last projected transition.
func (m *Mirror) CurrentState() StateUpdate {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.det != nil && m.det.haveUp {
		return m.det.lastUp
	}
	return StateUpdate{State: domain.StateWorking, At: time.Now()}
}

// notifyState pushes a transition to every attached session socket —
// superseded pending transitions replace, never queue.
func (m *Mirror) notifyState(u StateUpdate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.stateSubs {
		select {
		case ch <- u:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- u:
			default:
			}
		}
	}
}

// ProjectDetection applies central-side dedup of one evaluated detection.
// Returns changed=false when the state key is unchanged — the reconcile
// refresh deduplicates here rather than rewriting durable rows. The prev
// state returns for alert transition rendering.
func (m *Mirror) ProjectDetection(key string, st domain.SessionState, u StateUpdate, process, tool, pinStatus string) (changed bool, prev domain.SessionState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.det == nil {
		m.det = &detProjection{}
	}
	// operator-surface truth updates even on deduped refreshes — pin
	// verification landing without a state change is still fresher truth
	m.det.process = process
	m.det.tool = tool
	m.det.pinStatus = pinStatus
	if m.det.lastKey == key && m.det.havePrev {
		return false, m.det.prevState
	}
	prev = m.det.prevState
	if !m.det.havePrev {
		prev = ""
	}
	m.det.lastKey = key
	m.det.prevState = st
	m.det.havePrev = true
	m.det.lastUp = u
	m.det.haveUp = true
	return true, prev
}

// DetectionView exposes the projected truth for the needs-you registry —
// zero values when nothing has evaluated yet.
func (m *Mirror) DetectionView() (u StateUpdate, process, tool, pinStatus string, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.det == nil || !m.det.haveUp {
		return StateUpdate{}, "", "", "", false
	}
	return m.det.lastUp, m.det.process, m.det.tool, m.det.pinStatus, true
}

// NotifyState fans one projected transition to attached session sockets.
func (m *Mirror) NotifyState(u StateUpdate) { m.notifyState(u) }

// AlertEdge decides whether this transition persists an alert row — the
// same once-per-wait-episode bookkeeping local detection applies: an
// alert fires on a real edge, re-arming only after a non-waiting dwell of
// at least rearm so redraw flaps can't respawn rows.
func (m *Mirror) AlertEdge(prev, st domain.SessionState, now time.Time, rearm time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.det == nil {
		m.det = &detProjection{}
	}
	d := m.det
	if st == domain.StateWaitingForInput {
		d.unwaitSince = time.Time{}
		if !d.waitAlertedAt.IsZero() {
			return false // already alerted this wait episode
		}
		if st != prev {
			d.waitAlertedAt = now
			return true
		}
		return false
	}
	if st == domain.StateDone || st == domain.StateError {
		return st != prev // terminal-adjacent edges alert every time
	}
	if d.unwaitSince.IsZero() {
		d.unwaitSince = now
	}
	if !d.waitAlertedAt.IsZero() && now.Sub(d.unwaitSince) >= rearm {
		d.waitAlertedAt = time.Time{}
	}
	return false
}
