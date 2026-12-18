// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2+A8 — the SSH
// composer escalation. The pin constraint is a pure function of the
// tool version, but the version must be the ENDPOINT's own — a binary
// probed anywhere else is no evidence about what runs remotely. The
// standard is therefore the same invocation-time zero-staleness shape
// as the base probes: readlink the running process's exe, execute the
// licensed --version shape against exactly that binary, evaluate the
// pin constraint, then re-detect over the central screen mirror's
// frozen frame. Four probes worst case, invocation-priced, rare by
// construction — and every failure is absence, never a positive.
package session

import (
	"context"
	"regexp"
	"strconv"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/proc"
)

// sshVersionTokenRe reads the first X.Y(.Z) token — the same shape the
// node probe machinery and central's pin probing extract.
var sshVersionTokenRe = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)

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
	// inode. One round trip, zero path substitution windows: a replaced
	// or deleted binary path cannot substitute a successor version for
	// the running process's truth, because no path resolution ever
	// happens — execution is by proc-exe inode reference.
	procExe := "/proc/" + strconv.Itoa(fg.PID) + "/exe"
	out, err := m.probeSSH(ctx, probes.conn, probes.profileID,
		[]string{procExe, "--version"}, probes.timeout)
	if err != nil {
		return false
	}
	version := sshVersionTokenRe.FindString(string(out))
	if version == "" || !adapter.Satisfies(ad.Pin().Constraint, version) {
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
