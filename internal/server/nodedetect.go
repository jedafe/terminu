// Ref: .teos/sections/15-remote-node-daemon.md (Node-local detection —
// central consumption). Central projects node-evaluated detection into
// the same surfaces local detection feeds — durable state with the
// absorbing-terminal guard, agent.state broadcast, alert edges, and the
// per-session state/prompt socket feed. Central deduplicates the
// mandatory reconcile refresh: unchanged truth never rewrites rows.
package server

import (
	"context"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/node/ncontrol"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/session"
)

// handleNodeDetection projects one evaluated detection frame. Detection
// arrives only over a live authenticated channel — staleness coupling is
// structural: a disconnected node emits nothing, and central never acts
// on retained truth as if it were fresh urgency.
func (s *Server) handleNodeDetection(nodeID string, det *ncontrol.Detection) {
	mir := s.nodes.MirrorFor(det.SessionID)
	if mir == nil {
		return // detection for an unreconciled/expired session drops
	}

	st := domain.SessionState(det.State)
	switch st {
	case domain.StateWorking, domain.StateWaitingForInput, domain.StateDone, domain.StateError:
	default:
		st = domain.StateWorking // unregistered states never write
	}
	kind := domain.WaitKind(det.Kind)
	confidence := domain.Confidence(det.Confidence)

	// the browser-facing match reconstruction — prompt shape mirrors the
	// adapter contract; region is unknown remotely (the wire carries no
	// cell positions beyond the bottom rows, and none are needed)
	var match *adapter.StateMatch
	promptFP := ""
	if st != domain.StateWorking || det.Prompt != nil {
		match = &adapter.StateMatch{
			State:      st,
			Kind:       kind,
			Confidence: confidence,
			Evidence:   det.Evidence,
		}
		if det.Prompt != nil {
			p := &adapter.Prompt{
				Kind:  domain.WaitKind(det.Prompt.Kind),
				Title: det.Prompt.Title,
			}
			for _, o := range det.Prompt.Options {
				p.Options = append(p.Options, adapter.PromptOption{
					Label:   o.Label,
					Hint:    o.Hint,
					Input:   o.Input,
					Default: o.Default,
				})
			}
			match.Prompt = p
		}
		// Fingerprint the node's unstripped semantic truth before central
		// operator policy strips bytes for display — stripping must never
		// erase the identity difference between two actuation shapes.
		promptFP = adapter.SemanticFingerprint(match)
		// ADR-014 central operator policy — the node's strip enforces
		// target-scoped pin proof (inputs present already mean the node
		// verified the binary against the pin), but the operator opt-in,
		// the confidence floor, and the eligible-kind set are central
		// operator policy the node knows nothing about. Stripping is the
		// default shape here exactly as it is in local detection.
		if !nodeActuationAllowed(s.cfg.PromptActionsOn(), match) {
			match = stripNodePromptInputs(match)
		}
	}

	key := nodeDetectionKey(det, string(st), pinStatusOf(det), promptFP)
	now := time.Now()
	u := nodecentral.StateUpdate{State: st, Match: match, At: now}

	process, tool, pinStatus := "", "", ""
	if det.Process != nil {
		process = det.Process.Name
	}
	if det.Pin != nil {
		pinStatus = det.Pin.Status
	}
	tool = det.Tool

	changed, prev := mir.ProjectDetection(key, st, u, process, tool, pinStatus)
	if !changed {
		return // central dedup of the reconcile refresh — no rewrite, no re-emit
	}

	// durable write with the absorbing-terminal guard — a detection in
	// flight across the death boundary absorbs rather than resurrecting
	if !s.mgr.SetStateDetectedNode(context.Background(), det.SessionID, st, det.Kind, det.Confidence, det.Evidence) {
		return
	}

	mir.NotifyState(u)

	// detection-bound agents claim the row's tool on first bind — the
	// same persistence local detection applies, so the needs-you
	// terminal tail and /api/agents read one truth source
	if tool != "" {
		go s.mgr.SetToolIfEmpty(det.SessionID, tool)
	}
	s.bus.Pub(session.Event{
		Type:       "agent.state",
		SessionID:  det.SessionID,
		Process:    process,
		Tool:       tool,
		PinStatus:  pinStatus,
		State:      string(st),
		Kind:       string(kind),
		Confidence: confidence,
	})

	// alert edges — the same once-per-wait-episode discipline: a
	// low-confidence wait never persists an alert row
	if mir.AlertEdge(prev, st, now, time.Duration(s.cfg.AlertRearmSec)*time.Second) {
		if st == domain.StateWaitingForInput || st == domain.StateDone || st == domain.StateError {
			alertable := st != domain.StateWaitingForInput || confidence != domain.ConfidenceLow
			if alertable {
				s.mgr.Alert(det.SessionID, process, prev, st, kind, confidence)
			}
		}
	}
}

func nodeDetectionKey(det *ncontrol.Detection, state, pinStatus, promptFP string) string {
	// Process/tool identity participate exactly as they do in the node's
	// own dedup key: a foreground rebind is a detection-relevant transition
	// even when every prompt dimension is byte-identical — two different
	// programs can present the same generic prompt shape, and the projected
	// process truth must follow the binding rather than stranding the
	// predecessor's name in agent.state until unrelated output arrives.
	fgName := ""
	if det.Process != nil {
		fgName = det.Process.Name
	}
	return state + "|" + det.Kind + "|" + det.Confidence + "|" + det.Evidence + "|" + pinStatus + "|" + fgName + "|" + det.Tool + "|" + promptFP
}

func pinStatusOf(det *ncontrol.Detection) string {
	if det.Pin == nil {
		return ""
	}
	return det.Pin.Status
}

// nodeActuationAllowed is the central half of the ADR-014 gate for
// node-evaluated detection: opt-in, high confidence, eligible kind. The
// remaining conditions — pinned adapter, input-proof date, live version
// satisfaction — are node-proven before inputs enter the wire at all:
// their presence in the frame is the proof-of-proof, and central cannot
// re-probe a remote binary in any case (§15 target-scoped pin truth).
func nodeActuationAllowed(optIn bool, m *adapter.StateMatch) bool {
	if !optIn || m == nil || m.Prompt == nil {
		return false
	}
	if m.Confidence != domain.ConfidenceHigh {
		return false
	}
	switch m.Prompt.Kind {
	case domain.WaitPermission, domain.WaitConfirm, domain.WaitOption:
		return true
	default:
		return false
	}
}

// stripNodePromptInputs mirrors the local strip: copy-on-write, hints and
// labels intact, machine bytes gone.
func stripNodePromptInputs(m *adapter.StateMatch) *adapter.StateMatch {
	if m == nil || m.Prompt == nil {
		return m
	}
	out := *m
	prompt := *m.Prompt
	prompt.Options = append([]adapter.PromptOption(nil), m.Prompt.Options...)
	for i := range prompt.Options {
		prompt.Options[i].Input = ""
	}
	out.Prompt = &prompt
	return &out
}
