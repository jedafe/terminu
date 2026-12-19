// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2 — the composer
// evidence chain. Positive composer identification is invocation-time
// detection work, never cached pipeline state: the binding supplies the
// adapter, the pin store supplies verification truth, the foreground
// binder supplies process identity, and one frozen screen frame feeds
// a fresh Detect evaluation. Every link failing denies — the evidence
// is positive or absent, never assumed.
package session

import (
	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
)

// composerEvidence answers whether an invocation-time re-detection
// positively identifies a freetext composer for this session — the
// ADR-015 amendment A2 evidence chain, complete:
//
//  1. the session has a bound curated adapter (the detection pipeline's
//     own binding — an unbound session has no composer identity);
//  2. the tool's pin is verified target-correctly: the exact binary the
//     foreground process runs is measured invocation-time through its
//     kernel inode — never the PATH-resolved installed copy, which can
//     differ from the running one across every in-place upgrade. The
//     badge-oriented pin store deliberately does not feed this gate: it
//     measures a binary, while the gate requires evidence about the
//     process. InputVerifiedAt is deliberately not required either:
//     it proves adapter-curated keystroke semantics, and inserted text
//     claims none beyond ordinary typing;
//  3. the foreground process resolves fresh and matches the adapter —
//     the composer belongs to the tool that owns the input;
//  4. a fresh Detect over one frozen screen frame — never the cached
//     pipeline match — yields waiting-for-input, freetext kind, medium
//     or high confidence. Medium is admitted though actuation never
//     admits it: actuation commits answers, insertion never carries a
//     commit byte — the blast radii differ in kind (amendment A2).
//
// composerBinding is the local composer evidence chain's adapter
// anchor: the detection pipeline's OWN binding for this session. For
// local targets this is costless — the pin-verified requirement already
// gates availability on the pipeline having bound and probed the tool —
// and reliable, because local foreground resolution is instantaneous
// procfs truth at the first post-spawn evaluation. The SSH path
// deliberately does NOT use this anchor: the cached binding is
// output-driven gate state, exactly the staleness the amendment's
// zero-staleness chain exists to eliminate — SSH applies the same
// recognition logic (curated first-match) to invocation-time foreground
// evidence instead. ADR-015's corrective addendum records the
// resolution.
func (s *ptySession) composerBinding() adapter.Adapter {
	b := s.mgr.reg.bindingFor(s)
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ad
}

// The evaluation is pure adapter work over a frozen frame — the gate
// is detection's cost control, not a correctness requirement, and an
// insert invocation is exactly the operator-driven on-demand scan the
// trigger vocabulary already names.
func (r *registry) composerEvidence(s *ptySession) bool {
	ad := s.composerBinding()
	if ad == nil {
		return false
	}
	fg, err := s.Foreground()
	if err != nil || fg.PID == 0 {
		return false
	}
	if !ad.MatchesProcess(fg.Name(), fg.Argv) {
		return false
	}
	if !r.m.verifyProcessPin(ad.Pin(), fg.PID) {
		return false
	}
	ctx := &adapter.SessionCtx{
		SessionID:      s.rec.ID,
		FG:             fg,
		ScanBottomRows: r.m.cfg.ScanBottomRows,
		Trigger:        "on_demand",
	}
	m := ad.Detect(s.scr.Freeze(), ctx)
	if m == nil || m.State != domain.StateWaitingForInput || m.Prompt == nil {
		return false
	}
	if m.Prompt.Kind != domain.WaitFreetext {
		return false
	}
	return m.Confidence == domain.ConfidenceHigh || m.Confidence == domain.ConfidenceMedium
}
