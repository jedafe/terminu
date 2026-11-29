// Ref: .teos/sections/10-networking-ws-protocol.md (/ws/events)
// Broadcast bus for session lifecycle events.
package session

import (
	"sync"

	"github.com/jedafe/terminu/internal/domain"
)

// Event is one /ws/events broadcast frame — every frame carries `type`
// (the websocket-message-catalog registers the field name; the session
// socket uses the same tag). Lifecycle events ride SessionID/Session;
// agent.state carries the detection fields; alert carries Level +
// Transition.
type Event struct {
	Type string `json:"type"`
	// Seq is the bus-wide monotonic sequence — the events socket has no
	// replay channel and slow subscribers drop frames, so a gap in seq
	// is the client's only loss signal (it triggers a full refetch).
	Seq       uint64          `json:"seq,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	Session   *domain.Session `json:"session,omitempty"`

	// agent.state frame (catalog): fg process + detected state. Tool is
	// the bound adapter name when the fg matched a curated adapter —
	// it rebinds per fg change, so it rides every emit live.
	Process    string              `json:"process,omitempty"`
	Tool       string              `json:"tool,omitempty"`
	PinStatus  string              `json:"pin_status,omitempty"`
	State      domain.SessionState `json:"state,omitempty"`
	Kind       domain.WaitKind     `json:"kind,omitempty"`
	Confidence domain.Confidence   `json:"confidence,omitempty"`

	// alert frame (catalog): {level, session_id, transition}.
	Level      string `json:"level,omitempty"`
	Transition string `json:"transition,omitempty"`
}

// EventBus fans events to every subscriber — read-only broadcast socket.
type EventBus struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}
	next uint64
}

func NewEventBus() *EventBus {
	return &EventBus{subs: map[chan Event]struct{}{}, next: 1}
}

func (b *EventBus) Sub() chan Event {
	c := make(chan Event, 64)
	b.mu.Lock()
	b.subs[c] = struct{}{}
	b.mu.Unlock()
	return c
}

func (b *EventBus) Unsub(c chan Event) {
	b.mu.Lock()
	delete(b.subs, c)
	close(c)
	b.mu.Unlock()
}

func (b *EventBus) Pub(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e.Seq = b.next
	b.next++
	for c := range b.subs {
		select {
		case c <- e:
		default:
		}
	}
}
