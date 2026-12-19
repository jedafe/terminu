// Ref: .teos/sections/09-security-execution-broker.md — prompt-answer
// audit corroboration. Client-declared kind/label/mode are claims, not
// evidence. The server writes a row only when its own live prompt
// projection contains the same actuatable option with machine input
// bytes; the tool name is always server-derived. Uncorroborated frames
// are protocol anomalies and write nothing rather than becoming
// attacker-shaped forensic truth.
package server

import (
	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
)

type promptAuditTruth struct {
	tool  string
	match *adapter.StateMatch
}

// promptTruthFor resolves the server's own current prompt truth across
// the local and node projection paths. Tests may replace the seam; the
// production implementation never trusts client-supplied tool identity.
func (s *Server) promptTruthFor(sessionID string) (promptAuditTruth, bool) {
	if s.promptTruthHook != nil {
		return s.promptTruthHook(sessionID)
	}
	if s.mgr != nil {
		if sess, err := s.mgr.Attach(sessionID); err == nil {
			_, _, tool, _, terr := s.mgr.SessionContext(sessionID)
			if terr == nil && tool != "" {
				return promptAuditTruth{tool: tool, match: sess.CurrentState().Match}, true
			}
		}
	}
	if s.nodes != nil {
		if mir := s.nodes.MirrorFor(sessionID); mir != nil {
			u, _, tool, _, ok := mir.DetectionView()
			if ok && tool != "" {
				return promptAuditTruth{tool: tool, match: u.Match}, true
			}
		}
	}
	return promptAuditTruth{}, false
}

func validPromptAnswerKind(kind string) bool {
	switch domain.WaitKind(kind) {
	case domain.WaitPermission, domain.WaitConfirm, domain.WaitOption:
		return true
	default:
		return false
	}
}

// corroboratedPromptAnswer reports whether the server's live prompt
// projection contains exactly the declared actuatable answer. Requiring
// machine input is deliberate: a frame for a display-only/stripped option
// cannot be the human act the audit action means.
func corroboratedPromptAnswer(match *adapter.StateMatch, kind, label string) bool {
	if match == nil || match.Prompt == nil || !validPromptAnswerKind(kind) {
		return false
	}
	if string(match.Kind) != kind || string(match.Prompt.Kind) != kind {
		return false
	}
	for _, o := range match.Prompt.Options {
		if o.Label == label {
			return o.Input != ""
		}
	}
	return false
}
