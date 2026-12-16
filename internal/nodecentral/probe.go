// Ref: .teos/sections/15-remote-node-daemon.md (Probe execution is
// licensed, never ambient). Central validates probe shape against the
// compiled registry, deduplicates by probe ID, rate-limits pending
// cardinality, audits every licensing decision under the machine
// principal, and issues single-use channel-scoped permits. The small
// volatile permit cache may honestly be lost on an unclean central
// restart — a bounded duplicate version probe is preferable to treating
// permits as durable execution authority.
package nodecentral

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"log/slog"
	"path"

	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// probeDecision is central's volatile licensing record — permit or deny,
// keyed by the probe ID idempotence token.
type probeDecision struct {
	permit     bool
	reason     string // deny class
	executable string
	argvShape  []string
	tool       string
	sessionID  string
	consumed   bool // result arrived — the license is spent
}

// validateProbeShape enforces the compiled probe-shape registry: absolute
// executable, argv exactly [executable, "--version"] or
// [executable, "version"] — nothing else is licensable.
func validateProbeShape(f *ncontrol.ProbeRequest) string {
	if f.Executable == "" || !path.IsAbs(f.Executable) {
		return "shape_invalid"
	}
	if len(f.ArgvShape) != 2 || f.ArgvShape[0] != f.Executable {
		return "shape_invalid"
	}
	if f.ArgvShape[1] != "--version" && f.ArgvShape[1] != "version" {
		return "shape_invalid"
	}
	if f.Tool == "" || f.ProbeID == "" {
		return "shape_invalid"
	}
	return ""
}

// sameProbeRequest reports whether a retransmission is identical — the
// idempotence contract forbids mutating executable/argv under one ID.
func sameProbeRequest(d *probeDecision, f *ncontrol.ProbeRequest) bool {
	if d.executable != f.Executable || d.tool != f.Tool || len(d.argvShape) != len(f.ArgvShape) {
		return false
	}
	for i := range d.argvShape {
		if d.argvShape[i] != f.ArgvShape[i] {
			return false
		}
	}
	return true
}

// probeRequest implements the licensing decision. Idempotent under
// retransmission; conflicting reuse is a protocol error.
func (ch *channel) probeRequest(ctx context.Context, f *ncontrol.ProbeRequest) error {
	ch.mu.Lock()
	if ch.probeDecisions == nil {
		ch.probeDecisions = map[string]*probeDecision{}
	}
	if prior, ok := ch.probeDecisions[f.ProbeID]; ok {
		if !sameProbeRequest(prior, f) {
			ch.mu.Unlock()
			return fmt.Errorf("probe id %s reused with conflicting shape — protocol error", f.ProbeID)
		}
		// identical retransmission: the original decision stands — a
		// spent license is never re-issued on this channel, but a permit
		// unconsumed because the channel died is re-issued honestly on
		// the new incarnation (this cache is per-channel, so reaching
		// here with unconsumed=true means the node never consumed it)
		permit, reason := prior.permit, prior.reason
		consumed := prior.consumed
		ch.mu.Unlock()
		if consumed {
			return nil // spent — nothing more to license; result already central truth
		}
		return ch.writeProbeDecision(ctx, f.ProbeID, permit, reason)
	}

	// fresh request: validate shape before any license exists
	if cls := validateProbeShape(f); cls != "" {
		ch.probeDecisions[f.ProbeID] = &probeDecision{
			permit: false, reason: cls,
			executable: f.Executable, argvShape: append([]string(nil), f.ArgvShape...),
			tool: f.Tool, sessionID: f.SessionID,
		}
		ch.mu.Unlock()
		ch.m.auditProbe(ctx, ch.nodeID, f, false, cls)
		return ch.writeProbeDecision(ctx, f.ProbeID, false, cls)
	}

	// cardinality bound: the registered tunable is the count of licenses
	// OUTSTANDING — permitted and not yet consumed. Spent licenses and
	// denials are terminal answers, nothing is in flight for them, and
	// counting them means a long-lived channel silently ceases probing
	// after a fixed lifetime total: detection degrading to unverified
	// pins for exactly the steady-state deployments the channel is
	// designed to sustain. Retained tombstones still serve idempotent
	// retransmission and conflicting-reuse detection; their memory is
	// bounded in practice by probe rarity and channel lifetime, and a
	// node minting garbage IDs is already inside the trust boundary.
	inFlight := 0
	for _, d := range ch.probeDecisions {
		if d.permit && !d.consumed {
			inFlight++
		}
	}
	if inFlight >= ch.m.cfg.NodeProbeMaxInFlight {
		ch.mu.Unlock()
		ch.m.auditProbe(ctx, ch.nodeID, f, false, "rate_limited")
		return ch.writeProbeDecision(ctx, f.ProbeID, false, "rate_limited")
	}

	ch.probeDecisions[f.ProbeID] = &probeDecision{
		permit:     true,
		executable: f.Executable, argvShape: append([]string(nil), f.ArgvShape...),
		tool: f.Tool, sessionID: f.SessionID,
	}
	ch.mu.Unlock()
	ch.m.auditProbe(ctx, ch.nodeID, f, true, "")
	return ch.writeProbeDecision(ctx, f.ProbeID, true, "")
}

// writeProbeDecision emits the permit/deny frame.
func (ch *channel) writeProbeDecision(ctx context.Context, probeID string, permit bool, reason string) error {
	if permit {
		return ch.writeControl(ctx, &ncontrol.ProbePermit{
			Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbePermit},
			ProbeID:  probeID,
		})
	}
	return ch.writeControl(ctx, &ncontrol.ProbeDeny{
		Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TProbeDeny},
		ProbeID:  probeID,
		Reason:   reason,
	})
}

// probeResult consumes the license — single-use is enforced structurally:
// a second result under one ID cannot correspond to a licensed execution.
func (ch *channel) probeResult(f *ncontrol.ProbeResult) {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	if d, ok := ch.probeDecisions[f.ProbeID]; ok {
		d.consumed = true
	}
}

// auditProbe writes the licensing decision under the machine principal —
// the execution itself happens on the node; central's auditable act is
// the license. Argv is the exact structured shape, never raw output.
func (m *Manager) auditProbe(ctx context.Context, nodeID string, f *ncontrol.ProbeRequest, permit bool, reason string) {
	if m.q == nil {
		return
	}
	result := "permit"
	if !permit {
		result = "deny:" + reason
	}
	write := func() error {
		if m.br != nil {
			return m.br.Audit(ctx, broker.Op{
				Actor:  auth.NodePrincipal(nodeID),
				Action: "node.adapter_pin_probe",
				Target: f.Executable,
				Risk:   broker.RiskControlled,
				Argv:   append([]string(nil), f.ArgvShape...),
			}, result)
		}
		// broker-unwired unit harnesses — direct row, same shape
		argv, _ := json.Marshal(f.ArgvShape)
		return m.q.WriteAudit(ctx, gen.WriteAuditParams{
			Actor:  "node:" + nodeID,
			Action: "node.adapter_pin_probe",
			Target: f.Executable,
			Argv:   string(argv),
			Result: result,
		})
	}
	if err := write(); err != nil {
		slog.Warn("probe license audit write failed", "node", nodeID, "err", err)
	}
}
