// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A8 — node-local
// insert classification, control's half. The host answers base evidence
// (line discipline, foreground, screen state); control owns the composer
// escalation because detection is control's plane. For a base denial with
// a composer-shaped foreground, the host also captures the screen
// synchronously while handling the invocation and correlates that capture
// by gate id. Only that exact evaluation may resolve the invocation —
// never cached pipeline state and never a scan already queued before the
// invocation. Class labels are all that ever cross upward: no screen
// content, no argv — the privacy architecture is exactly preserved.
package nctrl

import (
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/inserttext"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
	"github.com/jedafe/terminu/internal/proc"
)

// classifySweepAfter bounds a pending classification's retention —
// central's round-trip timeout is the client-facing bound, and entries
// older than twice it are debris from dead hosts or lost frames, swept
// lazily so memory is never invocation-shaped.
const classifySweepAfter = 10 * time.Second

// pendingClassify is one in-flight classification. The escalation fields
// are set when the host's base denial passes the composer preconditions;
// scanGateID is the exact invocation-time capture correlation token and
// the only gate evaluation permitted to settle the invocation.
type pendingClassify struct {
	opID       string
	sessionID  string
	at         time.Time
	escalating bool
	baseDenial string
	scanGateID string
}

// classifyState is control's pending-invocation registry.
type classifyState struct {
	mu       sync.Mutex
	pendings map[string]*pendingClassify // opID → pending
}

func newClassifyState() *classifyState {
	return &classifyState{pendings: map[string]*pendingClassify{}}
}

// onClassifyRequest receives central's invocation. Ownership failure
// answers immediately and explicitly — never a silent hang, because the
// round trip is timeout-priced and an unknown session is stable truth.
func (c *Control) onClassifyRequest(f *ncontrol.ClassifyRequest) {
	host := c.hostForSession(f.SessionID)
	if host == nil {
		c.emitClassifyResult(f.OpID, f.SessionID, "", string(inserttext.DenyUnknownSession))
		return
	}
	if host.protocol < 2 {
		// Draining v1 generations are valid session owners, but their wire
		// contract predates classification. Deny without sending the
		// additive frame — strict codecs correctly treat it as fatal.
		c.emitClassifyResult(f.OpID, f.SessionID, "", string(inserttext.DenyUnsupportedTarget))
		return
	}
	c.cls.mu.Lock()
	swept := c.sweepClassifyLocked()
	c.cls.pendings[f.OpID] = &pendingClassify{opID: f.OpID, sessionID: f.SessionID, at: time.Now()}
	c.cls.mu.Unlock()
	for _, s := range swept {
		c.emitClassifyResult(s.opID, s.sessionID, "", string(inserttext.DenyEvidenceUnavailable))
	}
	host.writeControl(&hcontrol.ClassifyRequest{
		Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TClassifyRequest},
		OpID:      f.OpID,
		SessionID: f.SessionID,
	})
}

// onClassifyEvidence consumes the host's base answer. A positive class
// resolves directly. A denial evaluates the composer escalation
// preconditions — bound adapter matching the fresh foreground, verified
// target-correct pin — and either resolves with the base denial or arms
// the exact invocation-time scan the host captured synchronously while
// handling this classification.
func (c *Control) onClassifyEvidence(f *hcontrol.ClassifyEvidence) {
	c.cls.mu.Lock()
	p, ok := c.cls.pendings[f.OpID]
	c.cls.mu.Unlock()
	if !ok {
		return // late or duplicate — the invocation is already settled
	}
	if f.Class != "" {
		c.resolveClassify(f.OpID, f.Class, "")
		return
	}

	// Composer escalation preconditions, all invocation-time:
	// foreground matches a curated adapter, pin probe-verified. argv is
	// read from LOCAL procfs under the host-reported pgid — node-local
	// evidence exactly as the detection pipeline's own matching, never
	// wire content.
	denial := f.Denial
	if denial == "" {
		denial = string(inserttext.DenyEvidenceUnavailable)
	}
	if f.FgPGID == 0 {
		c.resolveClassify(f.OpID, "", denial)
		return
	}
	fg, err := proc.ForegroundPID(f.FgPGID)
	if err != nil || fg.PID == 0 {
		c.resolveClassify(f.OpID, "", denial)
		return
	}
	var bound adapter.Adapter
	for _, a := range adapter.Curated() {
		if a.MatchesProcess(fg.Name(), fg.Argv) {
			bound = a
			break
		}
	}
	if bound == nil || c.pinStatusFor(bound.Pin(), fg.PID) != adapter.PinVerified {
		c.resolveClassify(f.OpID, "", denial)
		return
	}

	// preconditions hold — only the host's synchronously captured scan may
	// settle this invocation. Absent correlation, fail closed: accepting the
	// next pipeline scan would admit evidence captured before invocation
	// whenever trigger traffic was already queued.
	if f.ScanGateID == "" {
		c.resolveClassify(f.OpID, "", denial)
		return
	}
	c.cls.mu.Lock()
	if p, ok = c.cls.pendings[f.OpID]; ok {
		p.escalating = true
		p.baseDenial = denial
		p.scanGateID = f.ScanGateID
		c.cls.mu.Unlock()
	} else {
		c.cls.mu.Unlock()
		return // superseded/settled while unlocking
	}
}

// resolveClassifyEscalation is evaluateSession's hook: only the evaluation
// of the exact gate capture created synchronously for the invocation may
// settle it. A stale or merely concurrent scan — even one evaluated after
// the invocation began — is not causally invocation-time evidence.
// The match parameter is the ADAPTER TIER's result exclusively: the
// generic fallthrough never crosses this boundary, because a generic
// freetext match is not composer knowledge — the class asserts a
// recognized agent's composer, and only the curated adapter's own
// detection carries that recognition (ADR-015 amendment A2).
func (c *Control) resolveClassifyEscalation(sid, gateID string, match *adapter.StateMatch) {
	c.cls.mu.Lock()
	var ops []string
	for id, p := range c.cls.pendings {
		if p.sessionID == sid && p.escalating && p.scanGateID == gateID {
			ops = append(ops, id)
		}
	}
	c.cls.mu.Unlock()
	if len(ops) == 0 {
		return
	}
	composer := match != nil &&
		match.State == domain.StateWaitingForInput &&
		match.Prompt != nil &&
		match.Prompt.Kind == domain.WaitFreetext &&
		(match.Confidence == domain.ConfidenceHigh || match.Confidence == domain.ConfidenceMedium)
	for _, id := range ops {
		c.cls.mu.Lock()
		p := c.cls.pendings[id]
		c.cls.mu.Unlock()
		if p == nil {
			continue
		}
		if composer {
			c.resolveClassify(id, string(inserttext.ClassAgentComposer), "")
		} else {
			c.resolveClassify(id, "", p.baseDenial)
		}
	}
}

// resolveClassify settles one invocation exactly once — emission and
// deletion are one critical section so a late frame can never resolve
// an already-settled operation.
func (c *Control) resolveClassify(opID, class, denial string) {
	c.cls.mu.Lock()
	p, ok := c.cls.pendings[opID]
	if ok {
		delete(c.cls.pendings, opID)
	}
	c.cls.mu.Unlock()
	if !ok {
		return
	}
	c.emitClassifyResult(opID, p.sessionID, class, denial)
}

func (c *Control) emitClassifyResult(opID, sessionID, class, denial string) {
	c.emitMachine(&ncontrol.ClassifyResult{
		Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TClassifyResult},
		OpID:      opID,
		SessionID: sessionID,
		Class:     class,
		Denial:    denial,
	})
}

// dropSessionClassify settles pendings when their session exits —
// evaluated truth never survives the session it describes, and neither
// does the invocation: the answer is unknown_session, the honest routing
// fact, emitted at deletion time rather than left for central's timeout
// to burn. Late frames for the settled operations drop harmlessly —
// central forgets the pending when its own wait ends, and duplicate
// answers are attribution noise, never double effects.
func (c *Control) dropSessionClassify(sid string) {
	if c.cls == nil {
		return // no constructor initialization — nothing can be pending
	}
	c.cls.mu.Lock()
	var dropped []*pendingClassify
	for id, p := range c.cls.pendings {
		if p.sessionID == sid {
			delete(c.cls.pendings, id)
			dropped = append(dropped, p)
		}
	}
	c.cls.mu.Unlock()
	for _, p := range dropped {
		c.emitClassifyResult(p.opID, p.sessionID, "", string(inserttext.DenyUnknownSession))
	}
}

// sweepClassifyLocked collects aged-out pendings for explicit denial —
// a pending deleted silently burns central's full round-trip timeout for
// no reason, when control already knows the invocation can never
// complete. The caller emits the denials after unlocking: emission is
// machine traffic and never happens inside the registry critical
// section.
func (c *Control) sweepClassifyLocked() []*pendingClassify {
	cutoff := time.Now().Add(-classifySweepAfter)
	var swept []*pendingClassify
	for id, p := range c.cls.pendings {
		if p.at.Before(cutoff) {
			delete(c.cls.pendings, id)
			swept = append(swept, p)
		}
	}
	return swept
}
