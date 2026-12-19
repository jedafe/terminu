// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2+A8 — the SSH
// composer escalation. The pin constraint is a pure function of the
// tool version, but the version must be the ENDPOINT's own — a binary
// probed anywhere else is no evidence about what runs remotely. The
// standard is therefore the same invocation-time zero-staleness shape
// as the base probes: execute the running process's own proc-exe inode
// inside before/after endpoint stat identity revalidation, evaluate the
// pin constraint, then re-detect over the central screen mirror's
// frozen frame. Five probes worst case, invocation-priced, rare by
// construction — and every failure is absence, never a positive.
package session

import (
	"context"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/proc"
)

// sshComposerEvidence evaluates the amendment A2 chain for an SSH
// target, every link invocation-time:
//
//  1. the fresh foreground evidence matches a curated adapter — the
//     selection is the detection pipeline's own recognition logic
//     (Curated first-match) applied to invocation-time process truth.
//     Deliberately NOT the pipeline's cached binding: the binding is
//     gate-evaluation state, and gate evaluations are output-driven —
//     a composer that went idle before the scrape correlated would
//     make the invocation depend on cache freshness, the exact
//     staleness amendment A8 exists to eliminate. The node escalation
//     teaches the same shape: its resolution binding is produced by
//     the invocation's own fresh scan, never read back from before;
//  2. the licensed shape — argv exactly [/proc/<pid>/exe, --version] —
//     executes the running binary's own kernel inode on the endpoint.
//     The proc-exe form is deliberately stronger than resolving a path
//     first: the kernel answers the original inode even when the path
//     was replaced or deleted underneath a running process, so the
//     version measured is always the running binary's own — never a
//     successor's, never argv[0]-derived (which the process controls);
//  3. the extracted version satisfies the pin constraint. Honest
//     limitation, priced in the amendment: for interpreter-hosted tools
//     the exe is the runtime (node/bun/python), the measured version is
//     the runtime's, and the tool constraint fails toward denial —
//     absence of evidence, never a pretend positive;
//  4. a fresh Detect over the central screen mirror's frozen frame
//     yields waiting-for-input, freetext kind, medium or high
//     confidence — the same bar as every other target.
func (s *ptySession) sshComposerEvidence(ctx context.Context, fg proc.Info, probes sshProbes) bool {
	var ad adapter.Adapter
	for _, a := range adapter.Curated() {
		if a.MatchesProcess(fg.Name(), fg.Argv) {
			ad = a
			break
		}
	}
	if ad == nil || fg.PID == 0 {
		return false
	}
	m := s.mgr

	// Links 2+3: target-correct version proof against the kernel's own
	// inode, valid only across a before/after endpoint stat identity
	// revalidation. /proc/<pid>/exe is a live kernel reference, not a
	// frozen one: a process can die and its pid can recycle inside the
	// measurement window, so the version execution counts only when the
	// same executable inode is present on both sides of it.
	status, _, _, measured := m.measureSSHPinOnConn(ctx, probes.conn, probes.profileID,
		"ssh.insert_evidence", ad.Pin(), fg.PID, probes.timeout, m.pinProbeOutputCap())
	if !measured || status != adapter.PinVerified {
		return false
	}

	// Link 4: the invocation-time re-detection — never the cached
	// pipeline state — over one frozen frame of the central mirror.
	actx := &adapter.SessionCtx{
		SessionID:      s.rec.ID,
		FG:             fg,
		ScanBottomRows: m.cfg.ScanBottomRows,
		Trigger:        "on_demand",
	}
	match := ad.Detect(s.scr.Freeze(), actx)
	if match == nil || match.State != domain.StateWaitingForInput || match.Prompt == nil {
		return false
	}
	if match.Prompt.Kind != domain.WaitFreetext {
		return false
	}
	return match.Confidence == domain.ConfidenceHigh || match.Confidence == domain.ConfidenceMedium
}
