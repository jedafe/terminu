// Ref: .teos/sections/03-session-management.md, §05, §06 —
// session-state registry. Consumes trigger-gate events per session,
// binds the adapter by foreground process, runs Detect only on gate
// emits, and writes transitions (sessions.state + session_state_log +
// agent.state broadcast). Detection never happens off-gate.
package session

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/gate"
	"github.com/jedafe/terminu/internal/proc"
)

// registry tracks each live session's detected state — the "waiting-*"
// side of the state machine the process side (starting/done/error) runs
// through onExit.
type registry struct {
	m        *Manager
	adapters []adapter.Adapter
	mu       sync.Mutex
	bound    map[string]*binding

	// slash detection throttling — gate events fire per quiescence
	// tick; detect work is a DB diff + optional subprocess, not
	// per-tick work.
	slashMu   sync.Mutex
	slashAt   map[string]time.Time
	slashBusy map[string]bool
}

// slashDetectInterval is the minimum spacing between one session's
// gate-driven slash detects.
const slashDetectInterval = 3 * time.Second

// binding is one session's adapter slot + last emitted match. Mutated
// only by the session's consume goroutine; Bound() reads under b.mu.
type binding struct {
	mu       sync.Mutex
	target   domain.Target   // owning session target — target-correct pin evidence keys here
	ad       adapter.Adapter // nil → unadapted (generic tiers run)
	prebound adapter.Adapter // launch-profile fallback before the first curated process appears
	fg       proc.Info
	lastKey  string      // dedup key of last emitted match
	lastFG   string      // last fg name emitted — fg moves emit without a state change
	lastUp   StateUpdate // last emitted transition — session sockets resync from it
	lastPin  string      // last pin_status emitted — probe results emit on edges only
	seenProc bool        // a curated foreground process has been observed
	// Alert re-arm state: a waiting alert is persisted once per wait
	// episode. Flapping working↔waiting during a redraw can't respawn
	// rows — re-arm only after the session holds a non-waiting state
	// for TU_ALERT_REARM_S.
	waitAlertedAt time.Time
	unwaitSince   time.Time
}

func newRegistry(m *Manager) *registry {
	return &registry{
		m:         m,
		adapters:  adapter.Curated(),
		bound:     map[string]*binding{},
		slashAt:   map[string]time.Time{},
		slashBusy: map[string]bool{},
	}
}

// Register adds an adapter — later adapters get first-match priority
// order as appended (specific before generic is the caller's problem).
func (r *registry) register(a adapter.Adapter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters = append(r.adapters, a)
}

// watch starts the gate-event consumer for one session.
func (r *registry) watch(s *ptySession) {
	go r.consume(s)
}

func (r *registry) unwatch(id string) {
	r.mu.Lock()
	b := r.bound[id]
	delete(r.bound, id)
	r.mu.Unlock()
	if b == nil {
		return
	}
	b.mu.Lock()
	target, fg, ad := b.target, b.fg, b.ad
	b.mu.Unlock()
	// SSH pin evidence is process-scoped rather than inode-eternal; when
	// its owning session dies the evidence has no consumer and must not
	// accumulate as an unbounded daemon-lifetime process table.
	if ad != nil {
		r.m.dropSSHTargetPin(target, ad.Pin().Tool, fg)
	}
}

// consume runs Detect on each authorized gate event — this loop is the
// only place adapter.Detect is invoked in production. The gate's Events
// channel never closes, so the session's done is the exit signal.
func (r *registry) consume(s *ptySession) {
	ctx := &adapter.SessionCtx{SessionID: s.rec.ID, ScanBottomRows: r.m.cfg.ScanBottomRows}
	events := s.GateEvents()
	for {
		select {
		case <-s.done:
			return
		case e := <-events:
			r.handle(s, e, ctx)
		}
	}
}

// prebind arms a session's adapter slot at spawn time — launch profiles
// carry their tool identity, so detection is armed from the first byte
// rather than waiting for the first fg-process match (§05). Unknown
// tools still record the session as an agent (the profile marks it);
// they just get generic detection until a curated process appears.
func (r *registry) prebind(id, tool string) {
	s, err := r.m.Attach(id)
	if err != nil {
		return
	}
	b := r.bindingFor(s)
	if b == nil {
		return
	}
	if ad := adapter.ForTool(tool); ad != nil {
		b.mu.Lock()
		b.prebound = ad
		b.ad = ad
		b.mu.Unlock()
	}
}

// actuationAllowed is the complete ADR-014 eligibility policy, evaluated
// per match at emission time — never cached per session, because version
// probes and rebinds must degrade the next scan honestly. Every condition:
//
//  1. the operator opt-in is on (TU_PROMPT_ACTIONS=on; default-off);
//  2. the match comes from a pinned tool adapter — generic heuristic tiers
//     are permanently display-only whatever the opt-in says;
//  3. the pin carries InputVerifiedAt — output-fixture replay is not proof
//     of keystroke semantics (ADR-009);
//  4. target-correct evidence proves the foreground binary satisfies the pin constraint;
//  5. the match confidence is high — medium/low matches display with their
//     honesty badge but never actuate;
//  6. the prompt kind is permission, confirm, or option — freetext has no
//     adapter-curated answer by construction.
//
// Stripping is the default shape and enrichment the exception: an
// unevaluated or ineligible match carries no machine bytes at all.
func (r *registry) actuationAllowed(ad adapter.Adapter, m *adapter.StateMatch, pinStatus string) bool {
	if !r.m.cfg.PromptActionsOn() {
		return false
	}
	if ad == nil || m == nil || m.Prompt == nil {
		return false
	}
	if m.Confidence != domain.ConfidenceHigh {
		return false
	}
	switch m.Prompt.Kind {
	case domain.WaitPermission, domain.WaitConfirm, domain.WaitOption:
	default:
		return false
	}
	pin := ad.Pin()
	return pin.InputVerifiedAt != "" && pinStatus == adapter.PinVerified
}

// emissionShape applies the ADR-014 strip freshly for one emission —
// the only shape clients ever see. Stored matches keep their inputs as
// internal truth so pin upgrades can enrich them; nothing unstripped
// crosses the registry boundary.
func (r *registry) emissionShape(ad adapter.Adapter, m *adapter.StateMatch, pinStatus string) *adapter.StateMatch {
	if !r.actuationAllowed(ad, m, pinStatus) {
		return stripPromptInputs(m)
	}
	return m
}

// pinEdge propagates one tool's pin-status edge to every session bound
// to that tool. Emission shape is re-evaluated per session: inputs appear
// exactly when proof completes and vanish if a refresh degrades, so a
// card already on screen upgrades in place instead of waiting for prompt
// content to change — which for an idle waiting menu is effectively never.
func (r *registry) pinEdge(tool string) {
	r.mu.Lock()
	candidates := make([]*binding, 0, 2)
	ids := make(map[*binding]string)
	for id, b := range r.bound {
		b.mu.Lock()
		match := b.ad != nil && b.ad.Pin().Tool == tool
		b.mu.Unlock()
		if match {
			candidates = append(candidates, b)
			ids[b] = id
		}
	}
	r.mu.Unlock()

	for _, b := range candidates {
		id := ids[b]
		b.mu.Lock()
		target, fg, fgName := b.target, b.fg, b.lastFG
		ad := b.ad
		b.mu.Unlock()
		pinStatus := adapter.PinUnknown
		if ad != nil {
			pinStatus = r.m.targetPinStatus(target, ad.Pin(), fg, false, nil)
		}
		b.mu.Lock()
		changed := pinStatus != b.lastPin
		if changed {
			b.lastPin = pinStatus
		}
		b.mu.Unlock()
		if !changed {
			continue
		}
		sess, err := r.m.Attach(id)
		if err != nil {
			continue // dead sessions have no subscribers — nothing to enrich
		}
		// Emit the session's whole last state, not just pin_status —
		// clients merge agent.state fields wholesale, so a frame
		// missing kind/confidence would clobber a real waiting match
		// (and could promote a low-confidence wait into needs-you).
		u := r.current(id)
		if u.State != "" {
			sess.notifyState(u)
		}
		ev := Event{
			Type: "agent.state", SessionID: id,
			Process: fgName, Tool: tool,
			State: string(u.State), PinStatus: pinStatus,
		}
		if u.Match != nil {
			ev.Kind = string(u.Match.Kind)
			ev.Confidence = u.Match.Confidence
		}
		r.m.events.Pub(ev)
	}
}

func stripPromptInputs(m *adapter.StateMatch) *adapter.StateMatch {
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

// handle resolves fg → binds adapter → detects → writes transition.
func (r *registry) handle(s *ptySession, e gate.Event, ctx *adapter.SessionCtx) {
	fg := e.FG
	if fg.PID == 0 {
		if f, err := s.Foreground(); err == nil {
			fg = f
		}
	}
	b := r.bindingFor(s)
	if b == nil {
		return // session already dead — nothing to write or emit
	}
	ctx.FG = fg
	ctx.Trigger = e.Reason.String()

	var replacedTool string
	var replacedFG proc.Info
	b.mu.Lock()
	if fg.PID != 0 && !sameBindingImage(fg, b.fg) {
		if b.ad != nil {
			replacedTool, replacedFG = b.ad.Pin().Tool, b.fg
		}
		b.fg = fg
		matched := r.match(fg) // process change → rebind adapter slot
		if matched != nil {
			b.seenProc = true
			b.ad = matched
		} else if b.prebound != nil && !b.seenProc {
			// A profile-launched agent can surface through a wrapper shell
			// before its first curated process sample. The fallback is only
			// valid in that pre-match window: once a curated foreground has
			// been observed, returning to an unmatched shell means the shell —
			// not the exited/suspended agent — owns user input.
			b.ad = b.prebound
		} else {
			b.ad = nil
		}
		// Persist the bind: /api/agents' terminal tail reads the row
		// (the in-memory binding dies with the session), so a detected
		// agent that was never profile-launched would otherwise vanish
		// from the registry the moment it exits.
		if matched != nil {
			tool := matched.Pin().Tool
			go func(id string) {
				_ = r.m.q.SetSessionToolIfEmpty(context.Background(),
					gen.SetSessionToolIfEmptyParams{Tool: tool, ID: id})
			}(s.rec.ID)
		}
	}
	ad := b.ad
	b.mu.Unlock()
	if replacedTool != "" {
		r.m.dropSSHTargetPin(s.rec.Target, replacedTool, replacedFG)
	}
	// Bound adapter → lazy version probe: once per tool per run, async —
	// the result feeds /api/adapters + pin_status on agent.state. Emit
	// only on a status edge (unknown → verified|unverified) — the
	// callback fires on every gate event for a bound tool.
	if ad != nil && fg.PID != 0 {
		tool := ad.Pin().Tool
		// The probe machinery is per-TOOL but this callback is per-scan:
		// the completion goroutine fires only the closure that initiated
		// it, so a single-session fanout would leave idle sibling sessions
		// stuck at their pre-proof strip — two devin sessions at the same
		// login menu would render different truth. The edge therefore fans
		// out to every session bound to the tool; each binding applies its
		// own changed-check, so scans cost an iteration but emissions stay
		// edge-only.
		r.m.pins.Probe(tool, func(string) { r.pinEdge(tool) })
	}

	// Slash detection rides the gate (§04): a rendered /-menu dirties
	// the screen, quiescence fires, and the new surface reaches the
	// store without a client fetch. Cooldown'd per session.
	r.maybeSlashDetect(s, ad, fg)

	var m *adapter.StateMatch
	// Detection reads one frozen frame, never the live screen: adapters
	// evaluate geometry across rows (option sequences, proximity
	// windows), and per-row locked reads tear when output lands mid-scan
	// — a torn pair can fabricate or destroy a prompt boundary that never
	// existed in any real frame. The node path is consistent by
	// construction (it decodes one gridv1 snapshot); this is the local
	// equivalent.
	frozen := s.scr.Freeze()
	if ad != nil {
		m = ad.Detect(frozen, ctx)
	} else {
		m = adapter.DetectGeneric(frozen, ctx)
	}
	// The match is stored UNSTRIPPED — the registry's internal truth.
	// Stripping happens freshly at every emission boundary instead:
	// the eligibility evaluation depends on live pin status, and a
	// strip applied here would destroy exactly the information a
	// completed probe needs to upgrade an already-displayed card.
	// (ADR-014: eligibility is per-frame at emission time — degradation
	// AND upgrade both propagate.)

	// nil match on an alive process = working (busy, no prompt seen).
	st := domain.StateWorking
	var kind domain.WaitKind
	var confidence domain.Confidence
	var evidence string
	if m != nil {
		st = m.State
		kind = m.Kind
		confidence = m.Confidence
		evidence = m.Evidence
	}
	// The pin dimension belongs in the dedup key: a probe completing
	// between two identical scans changes what the emission carries
	// (inputs stripped or not), so it must not dedup away.
	pinDim := ""
	if ad != nil {
		pinDim = r.m.targetPinStatus(s.rec.Target, ad.Pin(), fg, true, func() { r.pinEdge(ad.Pin().Tool) })
	}
	key := string(st) + "|" + string(kind) + "|" + string(confidence) + "|" + evidence + "|" + pinDim + "|" + adapter.SemanticFingerprint(m)
	b.mu.Lock()
	prev := b.lastUp.State
	stateChanged := key != b.lastKey
	fgChanged := fg.Name() != b.lastFG
	b.lastPin = pinDim
	if !stateChanged && !fgChanged {
		b.mu.Unlock()
		return // nothing changed — no write, no emit
	}
	if stateChanged {
		b.lastKey = key
		b.lastUp = StateUpdate{State: st, Match: m, At: time.Now()}
	}
	b.lastFG = fg.Name()
	b.mu.Unlock()

	if stateChanged {
		// The absorbing-terminal guard: a scan in flight across the death
		// boundary gets absorbed here — no write, no memory mutation, no
		// emit — rather than resurrecting the row as working forever.
		if !r.m.setStateDetected(context.Background(), s.rec.ID, st, string(kind), string(confidence), evidence) {
			return
		}
		s.setRecState(st)
		s.notifyState(StateUpdate{State: st, Match: r.emissionShape(ad, m, pinDim), At: time.Now()})
	}

	// agent.state carries the fg name + detected state — emit whenever
	// either changes so clients mirror the Agents() view live (tab
	// labels read Process/Tool; needs-you reads State). `alert` rows
	// persist only the EDGE (prev != st): a repeat detect of the same
	// wait is not a transition (§05).
	var tool, pinStatus string
	if ad != nil {
		tool = ad.Pin().Tool
		pinStatus = pinDim
	}
	r.m.events.Pub(Event{
		Type:       "agent.state",
		SessionID:  s.rec.ID,
		Process:    fg.Name(),
		Tool:       tool,
		PinStatus:  pinStatus,
		State:      string(st),
		Kind:       string(kind),
		Confidence: confidence,
	})

	if !stateChanged {
		return // pure fg move — alerts track state edges only
	}
	if st == domain.StateWaitingForInput || st == domain.StateDone || st == domain.StateError {
		// A low-confidence wait is a guess — the UI hints "may be
		// waiting" only; persisting it as an alert would promote a
		// guess into a row (AGENTS.md: never promote a low-conf wait).
		alertable := st != domain.StateWaitingForInput || confidence != domain.ConfidenceLow
		if alertable && b.alertEdge(prev, st, time.Now(), r.m.alertRearm()) {
			r.m.alert(s.rec.ID, fg.Name(), prev, st, kind, confidence)
		}
		return
	}

	// Non-waiting emit: sustained non-waiting re-arms the waiting alert.
	b.alertEdge(prev, st, time.Now(), r.m.alertRearm())
}

// alertEdge decides whether this transition persists an alert row and
// keeps the re-arm bookkeeping. An alert fires on a real edge (st !=
// prev); for waiting-for-input it fires once per wait episode — re-arm
// only after a non-waiting dwell of at least rearm, so redraw flaps
// can't respawn rows. Called for every emitted state change.
func (b *binding) alertEdge(prev, st domain.SessionState, now time.Time, rearm time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st == domain.StateWaitingForInput {
		b.unwaitSince = time.Time{}
		if !b.waitAlertedAt.IsZero() {
			return false // already alerted this wait episode
		}
		if st != prev {
			b.waitAlertedAt = now
			return true
		}
		return false
	}
	if st == domain.StateDone || st == domain.StateError {
		return st != prev
	}
	if b.unwaitSince.IsZero() {
		b.unwaitSince = now
	}
	if !b.waitAlertedAt.IsZero() && now.Sub(b.unwaitSince) >= rearm {
		b.waitAlertedAt = time.Time{}
	}
	return false
}

// alertLevel grades the catalog `alert` frame — waits need a human,
// errors need attention, done is informational.
func alertLevel(st domain.SessionState) string {
	switch st {
	case domain.StateError:
		return "warn"
	case domain.StateWaitingForInput:
		return "action"
	default:
		return "info"
	}
}

// transition renders "prev→next" for the alert frame; the first
// transition of a session has no prior emitted state.
func transition(prev, st domain.SessionState) string {
	if prev == "" || prev == st {
		return string(st)
	}
	return string(prev) + "→" + string(st)
}

// sameBindingImage is the adapter-binding identity of a foreground
// process. proc.Info.Same is only Unix process identity (pid+pgid); exec
// can replace the image in the same pid, and /proc cmdline can materialize
// a tick after comm. Since MatchesProcess keys on argv, either difference
// must re-run binding even though the process identity is unchanged.
func sameBindingImage(a, b proc.Info) bool {
	return a.Same(b) && a.Name() == b.Name() && slices.Equal(a.Argv, b.Argv)
}

func (r *registry) match(fg proc.Info) adapter.Adapter {
	name := fg.Name()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, a := range r.adapters {
		if a.MatchesProcess(name, fg.Argv) {
			return a
		}
	}
	return nil
}

// bindingFor returns the session's binding, creating it on first use.
// nil when the session is already dead — a handle() racing unwatch()
// must not resurrect a deleted map entry (that entry would never be
// removed: the consume goroutine is already gone).
func (r *registry) bindingFor(s *ptySession) *binding {
	select {
	case <-s.done:
		return nil
	default:
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, ok := r.bound[s.rec.ID]
	if !ok {
		b = &binding{target: s.rec.Target}
		r.bound[s.rec.ID] = b
	}
	return b
}

// Bound reports the adapter bound to a session, if any (for status UI).
func (r *registry) Bound(id string) (tool string, adapted bool) {
	r.mu.Lock()
	b, ok := r.bound[id]
	r.mu.Unlock()
	if !ok {
		return "", false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ad != nil {
		return b.ad.Pin().Tool, true
	}
	return "", false
}

// maybeSlashDetect hands one detection cycle to the server-installed
// hook — async (a probe may fork), dedup'd (one in flight), and at
// most once per slashDetectInterval per session. The app key prefers
// the bound tool — same rule as the context route.
func (r *registry) maybeSlashDetect(s *ptySession, ad adapter.Adapter, fg proc.Info) {
	if r.m.slashDetect == nil || fg.PID == 0 {
		return
	}
	app := fg.Name()
	if ad != nil {
		if t := ad.Pin().Tool; t != "" {
			app = t
		}
	}
	if app == "" {
		return
	}
	now := time.Now()
	r.slashMu.Lock()
	if r.slashBusy[s.rec.ID] || now.Sub(r.slashAt[s.rec.ID]) < slashDetectInterval {
		r.slashMu.Unlock()
		return
	}
	r.slashAt[s.rec.ID] = now
	r.slashBusy[s.rec.ID] = true
	r.slashMu.Unlock()
	lines := screenLines(s.scr)
	cwd := s.Rec().Cwd
	go func() {
		defer func() {
			r.slashMu.Lock()
			delete(r.slashBusy, s.rec.ID)
			r.slashMu.Unlock()
		}()
		r.m.slashDetect(s.rec.ID, app, cwd, lines)
	}()
}

// fgName is the last foreground process bound — read before unwatch on
// exit so agent.state still carries the process name.
// targetPinStatus exposes the session-scoped pin truth for operator
// surfaces. The PATH-global pin store remains boot/catalog freshness
// evidence only; a session row must describe the binary its foreground
// process is actually running.
func (r *registry) targetPinStatus(id string) string {
	r.mu.Lock()
	b, ok := r.bound[id]
	r.mu.Unlock()
	if !ok {
		return ""
	}
	b.mu.Lock()
	target, fg, ad := b.target, b.fg, b.ad
	b.mu.Unlock()
	if ad == nil {
		return ""
	}
	return r.m.targetPinStatus(target, ad.Pin(), fg, false, nil)
}

func (r *registry) fgName(id string) string {
	r.mu.Lock()
	b, ok := r.bound[id]
	r.mu.Unlock()
	if !ok {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fg.Name()
}

// lastState is the last emitted detected state — read before unwatch so
// the exit alert can name the transition it ended.
func (r *registry) lastState(id string) domain.SessionState {
	r.mu.Lock()
	b, ok := r.bound[id]
	r.mu.Unlock()
	if !ok {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastUp.State
}

// current returns the last emitted transition — session sockets resync
// from it so a client attaching after detection still sees the prompt.
func (r *registry) current(id string) StateUpdate {
	r.mu.Lock()
	b, ok := r.bound[id]
	r.mu.Unlock()
	if !ok {
		return StateUpdate{}
	}
	b.mu.Lock()
	ad, u, target, fg := b.ad, b.lastUp, b.target, b.fg
	b.mu.Unlock()
	pinStatus := adapter.PinUnknown
	if ad != nil {
		pinStatus = r.m.targetPinStatus(target, ad.Pin(), fg, false, nil)
	}
	u.Match = r.emissionShape(ad, u.Match, pinStatus)
	return u
}
