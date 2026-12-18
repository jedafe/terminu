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
	"strings"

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
//     composer belongs to the tool that owns the input;
//  2. the running process's exe resolves — readlink of the remote
//     /proc/<pid>/exe, never argv[0] (which the process controls);
//  3. the licensed shape — absolute exe, argv exactly [exe, --version]
//     — executes against exactly that binary on the endpoint, and the
//     extracted version satisfies the pin constraint;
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

	// Link 2: the exe truth. readlink's output is the kernel's own
	// answer — argv[0] is process-controlled and never evidence.
	out, err := m.probeSSH(ctx, probes.conn, probes.profileID,
		[]string{"readlink", "/proc/" + strconv.Itoa(fg.PID) + "/exe"}, probes.timeout)
	if err != nil {
		return false
	}
	exe := strings.TrimSpace(string(out))
	if exe == "" || !strings.HasPrefix(exe, "/") || strings.ContainsAny(exe, "\x00\n") {
		return false
	}
	// a deleted binary answers " (deleted)" — no honest probe target
	if strings.HasSuffix(exe, " (deleted)") {
		return false
	}

	// Link 3: target-correct version proof. The shape is exactly the
	// licensing discipline central enforces on node probes — absolute
	// executable, argv precisely [exe, --version] — executed here on
	// the endpoint the process actually runs on.
	out, err = m.probeSSH(ctx, probes.conn, probes.profileID,
		[]string{exe, "--version"}, probes.timeout)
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
