// Ref: .teos/sections/15-remote-node-daemon.md (Node-local detection)
// Node-control reconstructs read-only screen grids from detection
// snapshots and evaluates the same compiled adapter/generic tiers as
// central — adapters are pure functions over the screen view; the
// host/control boundary is the I/O boundary. Evaluation is edge-triggered
// with latest-state coalescing, never per-frame telemetry.
package nctrl

import (
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/node/gridv1"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
	"github.com/jedafe/terminu/internal/proc"
	"github.com/jedafe/terminu/internal/screen"
)

// gridview is the read-only adapter evaluation surface over one decoded
// snapshot grid — the same ScanRange semantics as the live screen.
type gridview struct {
	g *gridv1.Grid
}

func (v gridview) RowText(y int) string {
	if y < 0 || y >= v.g.Rows {
		return ""
	}
	var line strings.Builder
	for x := 0; x < v.g.Cols; x++ {
		c := v.g.Cells[y][x]
		if c.Rune == 0 {
			line.WriteByte(' ')
			continue
		}
		line.WriteRune(rune(c.Rune))
	}
	return strings.TrimRight(line.String(), " ")
}

func (v gridview) DefaultScope(bottomRows int) []screen.ScanRange {
	y := v.g.CursorY + 1 // include the cursor row
	top := v.g.Rows - bottomRows
	if top < 0 {
		top = 0
	}
	if y >= top {
		return []screen.ScanRange{{Y0: 0, Y1: v.g.Rows}}
	}
	return []screen.ScanRange{{Y0: 0, Y1: y}, {Y0: top, Y1: v.g.Rows}}
}

func (v gridview) Cursor() (x, y int, visible bool) {
	return v.g.CursorX, v.g.CursorY, v.g.CursorVisible
}

func (v gridview) Size() (cols, rows int) { return v.g.Cols, v.g.Rows }

// pendingGate is one coalesced unevaluated gate event — the snapshot
// arrives as the ordered binary frame after its event.
type pendingGate struct {
	event *hcontrol.GateEvent
	grid  *gridv1.Grid // nil until the correlated snapshot decodes
}

// sessionDetect is one session's evaluation pipeline state.
type sessionDetect struct {
	pending *pendingGate // at most one — superseded events are replaced
	ready   bool         // pending has its snapshot and awaits evaluation

	// scanBottomRows is central's propagated detection policy — control
	// remembers it from the spawn frame it forwarded; zero falls back to
	// the full grid in DefaultScope, which is the honest wide scan
	scanBottomRows int

	bound    adapter.Adapter
	seenProc bool
	lastFG   proc.Info
	lastKey  string // edge dedup: state|kind|confidence|evidence

	// reconcileOutstanding marks the mandatory post-reconciliation
	// refresh: the next evaluation emits with trigger reconcile even
	// when unchanged
	reconcileOutstanding bool
}

// detectState is the control-wide evaluation machinery.
type detectState struct {
	mu       sync.Mutex
	sessions map[string]*sessionDetect
	wake     chan struct{}
}

func newDetectState() *detectState {
	return &detectState{
		sessions: map[string]*sessionDetect{},
		wake:     make(chan struct{}, 1),
	}
}

func (d *detectState) session(id string) *sessionDetect {
	sd, ok := d.sessions[id]
	if !ok {
		sd = &sessionDetect{}
		d.sessions[id] = sd
	}
	return sd
}

func (d *detectState) poke() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// --- correlation intake -------------------------------------------------

// onGateEvent records a gate event as the session's pending evaluation —
// superseded events replace, never accumulate. Snapshot-unavailable
// events carry no evaluation input: nothing is fabricated.
func (c *Control) onGateEvent(ev *hcontrol.GateEvent) {
	c.det.mu.Lock()
	sd := c.det.session(ev.SessionID)
	sd.pending = &pendingGate{event: ev}
	sd.ready = false
	c.det.mu.Unlock()
	// no poke: readiness arrives with the snapshot
}

// onDetectionSnapshot correlates a detection-purpose binary snapshot to
// its session's pending gate event. Contract violations discard the
// evaluation as inconsistent — mismatched gate_id or seq means the screen
// grid is not evidence for that trigger time.
func (c *Control) onDetectionSnapshot(hdr *hcontrol.BinaryHeader, body []byte) {
	c.det.mu.Lock()
	sd, ok := c.det.sessions[hdr.SessionID]
	if !ok || sd.pending == nil || sd.ready {
		c.det.mu.Unlock()
		return
	}
	ev := sd.pending.event
	if hdr.GateID != ev.GateID || hdr.Seq != ev.OutputSeq {
		// inconsistent evidence — discard, never evaluate a skewed grid
		sd.pending = nil
		c.det.mu.Unlock()
		c.log.Warn("detection snapshot correlation mismatch — evaluation discarded",
			"session", hdr.SessionID, "want_gate", ev.GateID, "got_gate", hdr.GateID,
			"want_seq", ev.OutputSeq, "got_seq", hdr.Seq)
		return
	}
	c.det.mu.Unlock()

	z, err := gridv1.Decompress(body, c.cfg.SnapshotMaxKB*1024)
	if err != nil {
		c.log.Warn("detection snapshot decompress failed", "session", hdr.SessionID, "err", err)
		return
	}
	g, err := gridv1.Decode(z, c.cfg.SnapshotMaxKB*1024)
	if err != nil {
		c.log.Warn("detection snapshot decode failed", "session", hdr.SessionID, "err", err)
		return
	}

	c.det.mu.Lock()
	// re-validate under the lock: a newer event may have superseded
	// while the decode ran — the freshest trigger wins
	if sd.pending == nil || sd.pending.event.GateID != hdr.GateID {
		c.det.mu.Unlock()
		return
	}
	sd.pending.grid = g
	sd.ready = true
	c.det.mu.Unlock()
	c.det.poke()
}

// --- evaluation worker ---------------------------------------------------

// detectionWorker is the single evaluation goroutine — coalescing is
// structural: sessions hold at most one ready evaluation, and the worker
// drains whatever is ready when it runs. Trigger-authorized evaluation
// stays cheap even under churn because superseded grids never evaluate.
func (c *Control) detectionWorker(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-c.det.wake:
		}
		for c.evaluateOne() {
		}
	}
}

// evaluateOne finds one ready session and evaluates it. Returns false
// when nothing is ready — the worker sleeps until the next poke.
func (c *Control) evaluateOne() bool {
	c.det.mu.Lock()
	var (
		sid string
		pg  *pendingGate
		sd  *sessionDetect
	)
	for id, cand := range c.det.sessions {
		if cand.ready && cand.pending != nil {
			sid, pg, sd = id, cand.pending, cand
			cand.ready = false
			cand.pending = nil
			break
		}
	}
	if pg == nil {
		c.det.mu.Unlock()
		return false
	}
	// reconcile trigger: the mandatory post-reconciliation refresh labels
	// the first evaluation after channel reconciliation — a consume-time
	// decision because the gate itself knows nothing of channels
	reconcile := sd.reconcileOutstanding
	if reconcile {
		sd.reconcileOutstanding = false
	}
	c.det.mu.Unlock()

	// evaluation semantics follow how the scan was authorized (the
	// gate's own trigger); the wire label alone marks reconciliation
	wireTrigger := pg.event.Trigger
	if reconcile {
		wireTrigger = "reconcile"
	}
	c.evaluateSession(sid, pg, wireTrigger)
	return true
}

// evaluateSession runs the adapter/generic tiers over the reconstructed
// grid and emits the machine detection frame on edge transition —
// reconciliation refresh always emits per contract.
func (c *Control) evaluateSession(sid string, pg *pendingGate, wireTrigger string) {
	ev := pg.event
	// the adapter ctx carries authorization truth — a reconcile-labeled
	// frame still evaluates as the on_demand scan the host performed
	trigger := pg.event.Trigger
	if pg.grid == nil {
		return // unavailable snapshot: nothing fabricates an evaluation
	}

	// foreground binding — argv is read from LOCAL procfs under the
	// reported pid for adapter matching; it never crosses the wire
	var fg proc.Info
	var haveFG bool
	if ev.Process.PID != 0 {
		if info, err := proc.ForegroundPID(ev.Process.PGID); err == nil {
			fg, haveFG = info, true
		}
	}

	// adapter binding: rebind on process change, keep across events
	c.det.mu.Lock()
	sd := c.det.session(sid)
	// rebind on any identity change — Same() is pid+pgid, but exec
	// preserves the pid while replacing the image: the name comparison
	// catches shell→tool exec replacement exactly as central's binding
	// image comparison does
	if haveFG && (!sd.seenProc || !fg.Same(sd.lastFG) || fg.Name() != sd.lastFG.Name()) {
		sd.bound = nil
		for _, a := range adapter.Curated() {
			if a.MatchesProcess(fg.Name(), fg.Argv) {
				sd.bound = a
				break
			}
		}
	}
	if haveFG {
		sd.lastFG, sd.seenProc = fg, true
	}
	bound := sd.bound
	scanRows := sd.scanBottomRows // written by the machine loop — copy under lock
	c.det.mu.Unlock()

	// licensed pin verification: a new adapter bind kicks the probe flow
	// for the exact target executable — bounded cardinality, in-flight
	// dedup, never ambient execution
	if bound != nil && haveFG {
		c.ensureProbe(sid, bound.Pin().Tool, bound.Pin().Constraint, bound.Pin().VersionPattern, fg.PID)
	}

	c.log.Debug("detection evaluating", "session", sid, "trigger", trigger,
		"have_fg", haveFG, "fg_pid", fg.PID, "fg_name", fg.Name(), "bound", bound != nil)
	view := gridview{pg.grid}
	// adapterMatch is tracked with its provenance intact: the composer
	// escalation's evidence is the curated adapter's own recognition,
	// never the generic fallthrough — a G3 '?' line is a regex over
	// text any tool can print, while the composer class asserts a
	// recognized agent's input surface. The two tiers share the match
	// variable for state emission, but only the adapter tier may carry
	// composer truth across the escalation boundary.
	var adapterMatch *adapter.StateMatch
	if bound != nil {
		ctx := &adapter.SessionCtx{
			SessionID: sid,
			FG:        fg,
			Trigger:   trigger,
		}
		adapterMatch = bound.Detect(view, ctx)
	}
	match := adapterMatch
	if match == nil {
		match = adapter.DetectGeneric(view, &adapter.SessionCtx{SessionID: sid, FG: fg, ScanBottomRows: scanRows, Trigger: trigger})
	}

	// nil match on a live process is working — the exact central rule;
	// "idle" is not a catalogued session state and undetectable means
	// screen-model failure, which a successful grid decode contradicts
	state, kind, confidence, evidence := "working", "", "", ""
	if match != nil {
		state = string(match.State)
		kind = string(match.Kind)
		confidence = string(match.Confidence)
		evidence = match.Evidence
	}

	// insert classification escalation: a pending invocation settles
	// from this fresh evaluation regardless of edge dedup — the match
	// is invocation-time evidence even when it equals the last emitted
	// state, and the escalation's scan exists exactly to produce it.
	// The adapter tier's match only — a generic freetext hit is not
	// composer knowledge (ADR-015 amendment A2: positive identification
	// is the pinned adapter's own recognition).
	c.resolveClassifyEscalation(sid, ev.GateID, adapterMatch)

	// edge dedup: only transitions emit — reconciliation refresh and
	// process re-triggers are the deliberate exceptions per contract
	// the key carries process+tool identity — a foreground rebind is a
	// detection-relevant transition even when the state word is unchanged
	// (the spec's process re-trigger exception); pin status rides so
	// verification edges emit too
	fgKey, toolKey, pinKey := "", "", ""
	if haveFG {
		fgKey = fg.Name()
	}
	if sd.bound != nil {
		toolKey = sd.bound.Pin().Tool
		pinKey = c.pinStatusFor(sd.bound.Pin(), fg.PID)
	}
	key := state + "|" + kind + "|" + confidence + "|" + evidence + "|" + pinKey + "|" + fgKey + "|" + toolKey + "|" + adapter.SemanticFingerprint(match)
	c.det.mu.Lock()
	changed := key != sd.lastKey
	if changed {
		sd.lastKey = key
	}
	c.det.mu.Unlock()
	if !changed && wireTrigger != "reconcile" {
		return
	}

	c.log.Debug("detection emitting", "session", sid, "state", state, "changed", changed, "wire", wireTrigger)
	c.emitDetection(sid, ev, state, kind, confidence, evidence, match, fg, haveFG, wireTrigger)
}

// --- emission --------------------------------------------------------------

// emitDetection writes the machine detection frame — small evaluated
// metadata with exact position correlation. Prompt input bytes ride only
// when a verified target-correct pin allows them (the probe machinery);
// absent proof they are stripped exactly as central strips them.
func (c *Control) emitDetection(sid string, ev *hcontrol.GateEvent, state, kind, confidence, evidence string, match *adapter.StateMatch, fg proc.Info, haveFG bool, trigger string) {
	det := &ncontrol.Detection{
		Envelope:        ncontrol.Envelope{V: 1, Type: ncontrol.TDetection},
		SessionID:       sid,
		GateID:          ev.GateID,
		Trigger:         trigger,
		State:           state,
		Kind:            kind,
		Confidence:      confidence,
		Evidence:        evidence,
		OutputSeq:       ev.OutputSeq,
		InputEpoch:      ev.InputEpoch,
		InputAppliedSeq: ev.InputAppliedSeq,
		TimeMS:          timeNowMS(),
	}
	if haveFG {
		det.Process = &ncontrol.DetectionProcess{
			PID: fg.PID, PGID: fg.PGID, Name: fg.Name(),
		}
	}
	// pin: target-correct evidence comes from the probe machinery — the
	// constraint is known at bind time even before verification
	if sd := c.detSession(sid); sd != nil && sd.bound != nil {
		pin := sd.bound.Pin()
		det.Tool = pin.Tool
		det.Pin = &ncontrol.DetectionPin{
			Constraint: pin.Constraint,
			Status:     c.pinStatusFor(pin, fg.PID),
		}
	}
	if match != nil && match.Prompt != nil {
		dp := &ncontrol.DetectionPrompt{
			Kind:  string(match.Prompt.Kind),
			Title: match.Prompt.Title,
		}
		sd := c.detSession(sid)
		allowInput := sd != nil && sd.bound != nil && sd.bound.Pin().InputVerifiedAt != "" && det.Pin != nil && det.Pin.Status == "verified"
		for _, o := range match.Prompt.Options {
			opt := ncontrol.DetectionPromptOption{
				Label:   o.Label,
				Hint:    o.Hint,
				Default: o.Default,
			}
			if allowInput {
				opt.Input = o.Input
			}
			dp.Options = append(dp.Options, opt)
		}
		det.Prompt = dp
	}
	c.emitMachine(det)
}

// timeNowMS is the node-local diagnostic timestamp.
func timeNowMS() int64 {
	return time.Now().UnixMilli()
}

// detSession exposes one session's pipeline state for pin wiring.
func (c *Control) detSession(sid string) *sessionDetect {
	c.det.mu.Lock()
	defer c.det.mu.Unlock()
	return c.det.sessions[sid]
}

// pinStatusFor reports target-correct pin truth from the probe machinery
// at the evaluation's own invocation-time foreground — never the cached
// pipeline foreground, whose lastFG may still name the shell in a young
// session or a dead process past an exit edge. Before the first
// successful probe the honest answer is unknown — the adapter still runs
// (badged unverified) exactly as central runs it.
func (c *Control) pinStatusFor(pin adapter.AdapterPin, pid int) string {
	return c.pinStatusByTool(pin.Tool, pid)
}

// dropDetection discards one session's pipeline state at retirement —
// evaluated truth is in-memory advisory and never survives the session.
func (c *Control) dropDetection(sid string) {
	c.det.mu.Lock()
	delete(c.det.sessions, sid)
	c.det.mu.Unlock()
}

// refreshDetectionAfterReconcile implements the mandatory
// post-reconciliation refresh: each live session gets a scan request —
// the host gate obtains current snapshot/process truth — and the next
// evaluation is labeled trigger reconcile, emitting even when unchanged.
func (c *Control) refreshDetectionAfterReconcile() {
	for _, host := range c.liveHostsSnapshot() {
		c.refreshHostDetection(host)
	}
}

func (c *Control) refreshHostDetection(host *hostConn) {
	host.mu.Lock()
	ids := make([]string, 0, len(host.sessions))
	for id := range host.sessions {
		ids = append(ids, id)
	}
	host.mu.Unlock()

	c.det.mu.Lock()
	for _, id := range ids {
		sd := c.det.session(id)
		sd.reconcileOutstanding = true
	}
	c.det.mu.Unlock()

	for _, id := range ids {
		// the host IPC is node-internal vocabulary — refresh scans carry
		// their honest internal trigger rather than borrowing view_open
		// (the machine catalog's constraint on what central may send)
		c.forwardToHost(&hcontrol.ScanRequest{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TScanRequest},
			SessionID: id,
			Reason:    "reconcile",
		}, id)
	}
}

// noteScanPolicy records central's propagated scan scope from the spawn
// frame — evaluation uses the same scope the host gate was configured
// with, never a node-local invention.
func (c *Control) noteScanPolicy(sid string, rows int) {
	c.det.mu.Lock()
	sd := c.det.session(sid)
	sd.scanBottomRows = rows
	c.det.mu.Unlock()
}
