// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — central's half
// of node input-context classification. The invocation is a bounded
// round trip: mint the correlation, register the pending answer, write
// the request on the machine channel, and await the node's answer inside
// the catalogued timeout. Every failure shape — offline channel, dead
// transport, timeout, node denial — resolves toward denial; no path
// positive-classifies on absence of evidence.
package nodecentral

import (
	"context"
	"time"

	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// classifyAnswer is one pending invocation's resolution channel —
// buffered so the frame handler never blocks on an abandoned wait.
type classifyAnswer struct {
	ch chan classifyOutcome
}

type classifyOutcome struct {
	class  string
	denial string
}

// clsMu/pendings are the invocation registry — keyed by the minted
// op_id, swept exactly when their waiters finish (timeout or answer),
// so memory is never channel-lifetime-shaped.
//
// ClassifySessionInput resolves one insert-no-enter input-context
// classification for a node session. The round trip crosses two ordered
// hops (central→control→host and back); the answer is a class label or
// denial, never screen content.
func (m *Manager) ClassifySessionInput(ctx context.Context, sessionID string) (class, denial string) {
	mir := m.MirrorFor(sessionID)
	if mir == nil {
		return "", "evidence_unavailable"
	}
	ch := m.onlineChannel(mir.NodeID)
	if ch == nil {
		return "", "evidence_unavailable"
	}
	ch.mu.Lock()
	selectedProtocol := ch.selectedProtocol
	ch.mu.Unlock()
	if selectedProtocol < 2 {
		// v1 is a complete pre-classify machine protocol. The additive v2
		// round trip must degrade as an unsupported target rather than
		// killing a mixed-generation peer with an unknown frame.
		return "", "unsupported_target"
	}
	opID := newID("cls_")
	answer := &classifyAnswer{ch: make(chan classifyOutcome, 1)}
	m.clsMu.Lock()
	if m.clsPendings == nil {
		m.clsPendings = map[string]*classifyAnswer{}
	}
	m.clsPendings[opID] = answer
	m.clsMu.Unlock()
	defer func() {
		m.clsMu.Lock()
		delete(m.clsPendings, opID)
		m.clsMu.Unlock()
	}()

	if err := ch.writeControl(ctx, &ncontrol.ClassifyRequest{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TClassifyRequest},
		OpID:      opID,
		SessionID: sessionID,
	}); err != nil {
		return "", "evidence_unavailable"
	}

	timeout := time.Duration(m.cfg.NodeClassifyTimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case out := <-answer.ch:
		return out.class, out.denial
	case <-wait.Done():
		// timeout is evidence absence, never a negative class — the
		// context may have been fine and the wire merely slow
		return "", "evidence_unavailable"
	}
}

// classifyResult resolves one pending invocation — correlation is the
// minted op_id, and an unknown id is a late/duplicate frame, dropped.
// The answer is wire input and validated as such: exactly one field may
// be present, class and denial must both come from their registered
// closed vocabularies, and anything else is evidence absence — a positive
// class or attacker-shaped reason is never taken on trust, because the
// audit row and the grant both carry exactly what central validated.
func (ch *channel) classifyResult(f *ncontrol.ClassifyResult) {
	ch.m.clsMu.Lock()
	answer, ok := ch.m.clsPendings[f.OpID]
	ch.m.clsMu.Unlock()
	if !ok {
		return
	}
	outcome := classifyOutcome{class: f.Class, denial: f.Denial}
	validClass := outcome.class != "" && inserttext.ValidClass(inserttext.Class(outcome.class))
	validDenial := outcome.denial != "" && inserttext.ValidDenial(inserttext.Denial(outcome.denial))
	exactlyOne := (outcome.class == "") != (outcome.denial == "")
	if !exactlyOne || (outcome.class != "" && !validClass) || (outcome.denial != "" && !validDenial) {
		outcome.class = ""
		outcome.denial = "evidence_unavailable" // malformed/unregistered wire answer — never a positive or attacker-shaped reason
	}
	select {
	case answer.ch <- outcome:
	default:
	}
}
