// Ref: .teos/sections/15-remote-node-daemon.md
// Central node-control plane: enrollment state, machine-channel registry,
// inventory reconciliation, and per-session mirror truth. One active
// channel per node; a valid node key is never authority over other nodes.
package nodecentral

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"log/slog"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// Manager owns the central side of every node-control channel: handshake,
// registry, replacement discipline, and reconciliation state. It never
// executes anything itself — spawn/terminate intent arrives through the
// brokered operator paths and leaves as machine frames.
type Manager struct {
	cfg *config.Config
	q   *gen.Queries
	db  *sql.DB // raw handle for the atomic consume+create transaction
	br  *broker.Broker

	mu        sync.Mutex
	channels  map[string]*channel // node ID → active channel
	enrollLog *attemptLog

	// replaceLog bounds authenticated replacement cadence per node —
	// copied state directories must not flap forever. replaceDenyLog
	// bounds the audit cardinality of rejections separately.
	replaceLog     *attemptLog
	replaceDenyLog *attemptLog

	// insert classification invocations — correlation registry for the
	// catalogued classify round trip (ADR-015 amendment)
	clsMu       sync.Mutex
	clsPendings map[string]*classifyAnswer

	// halfOpen tracks pre-auth upgrades globally — the distributed-probe
	// bound per-IP limiting cannot provide.
	halfOpenMu sync.Mutex
	halfOpen   map[string]int // source key → in-flight handshake count
	halfOpenAt *attemptLog

	// events fans operator-visible node facts into /ws/events. Wired by
	// the server — nil in unit tests, which assert DB truth instead.
	emit func(event string, payload map[string]any)

	// detHandler consumes evaluated detection — nil in unit tests
	detHandler func(nodeID string, det *ncontrol.Detection)

	// mirrors track per-session central output truth keyed by session ID.
	mirrorsMu sync.Mutex
	mirrors   map[string]*Mirror

	now func() time.Time
}

// SetBroker wires the execution-broker reference used for machine-evidence
// audit rows — enrollment consumption writes its security evidence inside
// the consume transaction itself, so identity creation and its audit never
// exist one without the other. Optional only for test harnesses; production
// wiring is mandatory.
func (m *Manager) SetBroker(br *broker.Broker) { m.br = br }

// New constructs the central node plane.
func New(cfg *config.Config, q *gen.Queries, db *sql.DB) *Manager {
	return &Manager{
		cfg:            cfg,
		q:              q,
		db:             db,
		channels:       map[string]*channel{},
		enrollLog:      newAttemptLog(),
		replaceLog:     newAttemptLog(),
		replaceDenyLog: newAttemptLog(),
		halfOpen:       map[string]int{},
		halfOpenAt:     newAttemptLog(),
		mirrors:        map[string]*Mirror{},
		now:            time.Now,
	}
}

// SetDetectionHandler wires the central consumption point for evaluated
// detection frames — the server projects them into session state,
// agent.state events, alerts, and per-session socket frames.
func (m *Manager) SetDetectionHandler(f func(nodeID string, det *ncontrol.Detection)) {
	m.mu.Lock()
	m.detHandler = f
	m.mu.Unlock()
}

// SetEmitter wires the operator-visible event fanout.
func (m *Manager) SetEmitter(f func(event string, payload map[string]any)) {
	m.mu.Lock()
	m.emit = f
	m.mu.Unlock()
}

func (m *Manager) emitEvent(event string, payload map[string]any) {
	m.mu.Lock()
	f := m.emit
	m.mu.Unlock()
	if f != nil {
		f(event, payload)
	}
}

// newID renders the catalogued compact lowercase-hex correlation shape.
func newID(prefix string) string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		panic(err) // crypto/rand failure is process-fatal, not recoverable
	}
	return prefix + hex.EncodeToString(buf)
}

// ErrChannelOffline marks session-affecting dispatch against a node with
// no active reconciled channel — callers surface node_unreachable.
var ErrChannelOffline = errors.New("node channel offline")

// ErrNotReconciled marks dispatch attempted before inventory completion —
// the handshake alone is never proof central and node agree.
var ErrNotReconciled = errors.New("channel inventory not reconciled")

// onlineChannel returns the node's active reconciled channel or nil.
func (m *Manager) onlineChannel(nodeID string) *channel {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := m.channels[nodeID]
	if ch == nil || !ch.reconciled() {
		return nil
	}
	return ch
}

// ChannelState is the operator-visible reachability projection input.
type ChannelState struct {
	Online bool
	// Reconciled reports dispatch-readiness: the inventory round-trip
	// completed and central incorporated durable truth. Online alone is
	// only authentication — operations lawfully refuse on an unreconciled
	// channel, so callers needing dispatch-readiness must use this.
	Reconciled bool
	Replaced   bool
	NodeID     string
	ConnID     string
	Instance   string
	Since      time.Time
	BuildVer   string
}

// State reports the node's current channel facts for reachability
// projection — derived, never stored node truth.
func (m *Manager) State(nodeID string) ChannelState {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch := m.channels[nodeID]
	if ch == nil {
		return ChannelState{NodeID: nodeID}
	}
	return ChannelState{
		Online: true, NodeID: nodeID, ConnID: ch.connID,
		Reconciled: ch.reconciled(),
		Instance:   ch.instance, Since: ch.activatedAt, BuildVer: ch.buildVer,
	}
}

// enrollLog bounds the public enrollment exchange per source IP.
//
// AdmitUpgrade applies the half-open admission discipline — per-source
// cadence plus the global cap — before an upgrade consumes handshake
// resources.
func (m *Manager) AdmitUpgrade(sourceKey string) error {
	return m.admission(sourceKey)
}

// ServeChannel runs one machine connection through handshake/inventory/
// steady state. Exported for the ws endpoint; returns when the channel dies.
func (m *Manager) ServeChannel(ctx context.Context, ws wsConn, sourceKey string) {
	m.serve(ctx, ws, sourceKey)
}

// EnrollAdmission implements TU_NODE_ENROLL_ATTEMPTS_PER_MIN — the public
// endpoint is deliberately unauthenticated, so source cadence is the only
// pre-validation bound.
func (m *Manager) EnrollAdmission(sourceKey string) bool {
	m.halfOpenMu.Lock()
	defer m.halfOpenMu.Unlock()
	now := m.now()
	// sibling logs share this mutex — sweeping both on either traffic
	// keeps residue bounded even when one shape goes quiet
	m.halfOpenAt.sweepLocked(now)
	return m.enrollLog.slot(sourceKey, m.cfg.NodeEnrollAttemptsPerMin, now)
}

// RevokeChannel closes any active channel for a node whose trust just
// ended — revocation applies now, not at the next reconnect.
func (m *Manager) RevokeChannel(nodeID string) {
	m.mu.Lock()
	ch := m.channels[nodeID]
	m.mu.Unlock()
	if ch != nil {
		ch.closeWithReason(reasonRevoked, "node trust revoked")
	}
}

// Close shuts every channel — central shutdown is a transport loss the
// nodes reconnect from, never a revocation.
func (m *Manager) Close() {
	m.mu.Lock()
	chs := make([]*channel, 0, len(m.channels))
	for _, ch := range m.channels {
		chs = append(chs, ch)
	}
	m.mu.Unlock()
	for _, ch := range chs {
		ch.closeWithReason("transport_loss", "central shutting down")
	}
}

// attemptLog is one fixed-window attempt discipline with memory honesty:
// per-key pruning alone only heals keys that are retried, so a source
// never seen again would leave dead residue forever — on the public
// enrollment endpoint that is memory growth an unauthenticated network
// controls. The whole-map sweep rides ordinary admission traffic at most
// once per minute rather than a janitor goroutine: memory stays bounded
// by one window's attempt volume.
type attemptLog struct {
	entries map[string][]time.Time
	swept   time.Time
}

func newAttemptLog() *attemptLog {
	return &attemptLog{entries: map[string][]time.Time{}}
}

// sweepLocked drops entries aged out of the one-minute window and the
// keys thereby emptied, at most once per minute of traffic.
func (l *attemptLog) sweepLocked(now time.Time) {
	if now.Sub(l.swept) < time.Minute {
		return
	}
	l.swept = now
	cutoff := now.Add(-time.Minute)
	for k, f := range l.entries {
		kept := f[:0]
		for _, t := range f {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(l.entries, k)
		} else {
			l.entries[k] = kept
		}
	}
}

// slot implements the per-key fixed-window attempt discipline shared by
// enrollment, half-open upgrades, and replacements.
func (l *attemptLog) slot(key string, perMin int, now time.Time) bool {
	l.sweepLocked(now)
	cutoff := now.Add(-time.Minute)
	kept := l.entries[key][:0]
	for _, t := range l.entries[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	l.entries[key] = kept
	if len(kept) >= perMin {
		return false
	}
	l.entries[key] = append(l.entries[key], now)
	return true
}

// admission decides whether a new upgrade may proceed to handshake —
// both the per-source cadence and the global half-open cap bind here.
func (m *Manager) admission(sourceKey string) error {
	m.halfOpenMu.Lock()
	defer m.halfOpenMu.Unlock()
	total := 0
	for _, n := range m.halfOpen {
		total += n
	}
	if total >= m.cfg.NodeMachineHalfOpenMax {
		return fmt.Errorf("global half-open cap reached")
	}
	m.enrollLog.sweepLocked(m.now())
	if !m.halfOpenAt.slot(sourceKey, m.cfg.NodeMachineHalfOpenPerMin, m.now()) {
		return fmt.Errorf("per-source half-open cadence exceeded")
	}
	return nil
}

func (m *Manager) halfOpenBegin(sourceKey string) {
	m.halfOpenMu.Lock()
	m.halfOpen[sourceKey]++
	m.halfOpenMu.Unlock()
}

func (m *Manager) halfOpenEnd(sourceKey string) {
	m.halfOpenMu.Lock()
	if m.halfOpen[sourceKey] <= 1 {
		delete(m.halfOpen, sourceKey)
	} else {
		m.halfOpen[sourceKey]--
	}
	m.halfOpenMu.Unlock()
}

// MirrorFor returns the central mirror for one node session — nil when
// the session is unknown to the node plane (a local/ssh session).
// MirrorsSnapshot enumerates the live mirror set for the needs-you
// merge — a copy under lock; the mirrors themselves are safe for
// concurrent use.
func (m *Manager) MirrorsSnapshot() []*Mirror {
	m.mirrorsMu.Lock()
	defer m.mirrorsMu.Unlock()
	out := make([]*Mirror, 0, len(m.mirrors))
	for _, mir := range m.mirrors {
		out = append(out, mir)
	}
	return out
}

func (m *Manager) MirrorFor(sessionID string) *Mirror {
	m.mirrorsMu.Lock()
	defer m.mirrorsMu.Unlock()
	return m.mirrors[sessionID]
}

// activation is the channel registry insert with replacement discipline:
// a second fully authenticated channel for the same node closes the
// older one with reason replaced, rate-bounded and audited. Replacements
// are machine-originated security evidence under the node principal;
// beyond-rate rejections audit at bounded cardinality — one evidence row
// per node per minute, never attacker-controlled row volume (§09).
func (m *Manager) activation(ch *channel) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replaceDenyLog.sweepLocked(m.now())
	if !m.replaceLog.slot(ch.nodeID, m.cfg.NodeChannelReplacePerMin, m.now()) {
		m.replaceLog.sweepLocked(m.now())
		if m.replaceDenyLog.slot(ch.nodeID, 1, m.now()) {
			m.auditChannelReplace(ch, nil, "deny:rate_limited")
		}
		return fmt.Errorf("replacement cadence exceeded")
	}
	if old := m.channels[ch.nodeID]; old != nil && old != ch {
		slog.Info("node channel replaced", "node", ch.nodeID, "old_conn", old.connID, "new_conn", ch.connID)
		m.auditChannelReplace(ch, old, "ok")
		go old.closeWithReason("replaced", "superseded by newer authenticated channel")
	}
	m.channels[ch.nodeID] = ch
	return nil
}

// auditChannelReplace writes the registered replacement evidence —
// connection/instance correlation in argv, never key material.
func (m *Manager) auditChannelReplace(ch *channel, old *channel, result string) {
	if m.br == nil || m.q == nil {
		return
	}
	oldConn, oldInst := "", ""
	if old != nil {
		oldConn, oldInst = old.connID, old.instance
	}
	argv := []string{oldConn, ch.connID, oldInst, ch.instance}
	if err := m.br.Audit(context.Background(), broker.Op{
		Actor:  auth.NodePrincipal(ch.nodeID),
		Action: "node.channel_replace",
		Target: ch.nodeID,
		Risk:   broker.RiskControlled,
		Argv:   argv,
	}, result); err != nil {
		slog.Warn("channel replace audit write failed", "node", ch.nodeID, "err", err)
	}
}

func (m *Manager) deactivation(ch *channel) {
	m.mu.Lock()
	if m.channels[ch.nodeID] == ch {
		delete(m.channels, ch.nodeID)
	}
	m.mu.Unlock()
	m.emitEvent("node.connection", map[string]any{
		"node_id": ch.nodeID, "state": "offline",
	})
}

// RevokeChannelForTest force-closes the node's live channel — test-only
// partition simulation; production severance is transport truth, not a
// manager call.
func (m *Manager) RevokeChannelForTest(nodeID string) {
	m.mu.Lock()
	ch := m.channels[nodeID]
	m.mu.Unlock()
	if ch != nil {
		ch.closeWithReason("replaced", "test partition")
	}
}
