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
	// State is wire-shaped as a plain string because the bus union carries
	// values from two registries: domain.SessionState for agent.state and
	// the conn state machine for ssh.connection. Emit sites cast at the
	// boundary — the type tag says which registry the value belongs to.
	Process   string `json:"process,omitempty"`
	Tool      string `json:"tool,omitempty"`
	PinStatus string `json:"pin_status,omitempty"`
	State     string `json:"state,omitempty"`
	// Kind is wire-shaped as a plain string for the same reason State
	// is: the union carries agent wait-kinds (permission/option/...) on
	// agent.state and operation kinds (spawn/terminate/...) on
	// node.operation — one wire key `kind`, the type tag disambiguates.
	// A second typed field would collide on the catalog key and Go's
	// duplicate-tag rule would silently drop both.
	Kind       string            `json:"kind,omitempty"`
	Confidence domain.Confidence `json:"confidence,omitempty"`

	// alert frame (catalog): {level, session_id, transition}.
	Level      string `json:"level,omitempty"`
	Transition string `json:"transition,omitempty"`

	// node.connection / node.changed / node.operation frames (catalog):
	// node truth rides these fields — never session data, never secret
	// material. OpID/OpKind/OpStage/ErrorClass carry the durable
	// node_ops projection for assisted lifecycle operations.
	NodeID     string `json:"node_id,omitempty"`
	OpID       string `json:"op_id,omitempty"`
	OpStage    string `json:"stage,omitempty"`
	ErrorClass string `json:"error_class,omitempty"`

	// ssh.connection frame (catalog): {profile_id, state, reason?}. The
	// conn state rides the shared State field — the union-shape bus struct
	// already carries it as a string, and the catalog's wire key is the
	// same `state`; only the type tag distinguishes which registry the
	// value belongs to. Reason is the failure class (never secret-shaped).
	ProfileID string `json:"profile_id,omitempty"`
	Reason    string `json:"reason,omitempty"`

	// files.progress frame (catalog): {transfer_id, instance, direction,
	// done, total, state}. Total is a pointer because null-until-honestly-
	// known is the wire contract; Done omits at zero — the zero value IS
	// the truth at activation, so absent reads correctly as zero bytes.
	// State rides the shared State field; the type tag disambiguates the
	// registry exactly as it does for ssh.connection.
	TransferID string `json:"transfer_id,omitempty"`
	Instance   string `json:"instance,omitempty"`
	Direction  string `json:"direction,omitempty"`
	Done       int64  `json:"done,omitempty"`
	Total      *int64 `json:"total,omitempty"`

	// project.scope / project.health frames (catalog): lossy Project OS
	// hints only. Clients refetch REST truth; neither frame carries corpus
	// content or enforcement meaning.
	ProjectID string `json:"project_id,omitempty"`
	ScopeID   string `json:"scope_id,omitempty"`
	RunID     string `json:"run_id,omitempty"`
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
