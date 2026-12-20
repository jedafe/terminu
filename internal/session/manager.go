// Ref: .teos/sections/03-session-management.md
// Registry: live PTY map + SQLite record. Restarts mark rows ended —
// records stay honest rather than pretending processes survive.
package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/hostctx"
	"github.com/jedafe/terminu/internal/proc"
	"github.com/jedafe/terminu/internal/screen"
	"github.com/jedafe/terminu/internal/shellenv"
)

// Manager is the session registry — the only PTY spawn point, reached
// exclusively through the broker.
type Manager struct {
	cfg *config.Config
	// sshConn is the SSH transport manager — wired by SetSSH. Spawning an
	// ssh target without it is a configuration error, never a panic.
	sshConn *conn.Manager
	q       *gen.Queries
	mu      sync.Mutex
	spawnMu sync.Mutex // serializes the cap-check→spawn sequence
	live    map[string]*ptySession

	// events fans session lifecycle out to /ws/events subscribers.
	events *EventBus

	// reg is the session-state registry — gate events → Detect →
	// waiting states (§06 pipeline consumer).
	reg *registry

	// pins tracks adapter pin status per tool — declared constraints
	// synced at boot, seen versions probed lazily on first bind.
	pins       *pinStore
	procPins   *procPinStore
	targetPins *targetPinStore

	targetPinSem     chan struct{}
	targetPinSemOnce sync.Once

	// br is the execution broker for daemon-originated probes (pin
	// probes, remote ps scrapes) — wired by SetBroker. scrape is the
	// per-profile remote process table cache (§08 remote detection).
	br     *broker.Broker
	scrape *scraper

	// env is the materialized managed shell layer — empty fields
	// degrade those shells to plain spawns.
	env shellenv.Env

	// slashDetect, when set, runs the server-side slash-command
	// detector for one session — installed via SetSlashDetect by the
	// server (registry + broker live there). Invoked from gate events
	// under a per-session cooldown.
	slashDetect func(sessionID, app, cwd string, lines []string)
}

var ErrNotFound = errors.New("session not found")
var ErrLimit = errors.New("session limit reached")
var ErrStillLive = errors.New("session still live — terminate before delete")

// ErrTargetUnsupported marks deferred or malformed target kinds so the
// HTTP layer answers 400 instead of a dead session row + 500.
var ErrTargetUnsupported = errors.New("target unsupported")

// ErrTargetUnknown marks a well-formed target reference whose configured
// profile does not exist — still caller-fixable input, but truthfully
// distinct from an unsupported target kind.
var ErrTargetUnknown = errors.New("target unknown")

// ErrTargetChanged marks a configured target whose endpoint moved while
// the operation was connecting. The operation must fail rather than
// execute on the pre-mutation machine; the caller may retry against the
// new endpoint deliberately.
var ErrTargetChanged = errors.New("target changed")

// ErrExecutable marks a spawn whose binary can't resolve locally — a
// caller-fixable problem (400), not an internal one. It wraps the binary
// name so the client can say what was missing.
var ErrExecutable = errors.New("executable not found")

// Sink-side caps every spawn route shares — the HTTP layer rejects
// oversize dims, internal callers (execute/launch) clamp here. cols×rows
// cells + scrollback are per-session memory; the winsize field is uint16.
const (
	maxPTYCols     = 512
	maxPTYRows     = 256
	maxSessionName = 128
)

func NewManager(cfg *config.Config, q *gen.Queries, bus *EventBus) *Manager {
	m := &Manager{cfg: cfg, q: q, live: map[string]*ptySession{}, events: bus}
	m.pins = newPinStore(q)
	m.procPins = newProcPinStore()
	m.targetPins = newTargetPinStore()
	m.scrape = newScraper(m)
	m.reg = newRegistry(m)
	m.env = shellenv.Materialize(cfg.DataDir)
	return m
}

// Recover marks rows that were live before restart as ended.
func (m *Manager) Recover(ctx context.Context) error {
	return m.q.MarkLiveSessionsEnded(ctx)
}

// resolvesLocally reports whether spawned binaries resolve on this
// daemon's PATH — true for container mode and host mode running as the
// target user; false for sudo-into-another-user and nsenter (the binary
// lives in the remote env — LookPath here would falsely reject it).
func (m *Manager) resolvesLocally() bool {
	switch m.cfg.LocalTargetMode {
	case "nsenter":
		return false
	case "host":
		u := m.cfg.HostUser
		return u == "" || u == currentUser()
	}
	return true // container
}

// SpawnPlan is the validated, side-effect-free spawn plan. Planning and
// execution are separate so the broker can audit the literal child argv
// before any process starts; the session row still records the logical
// in-session argv rather than the sudo/nsenter placement wrapper.
type SpawnPlan struct {
	rec      *domain.Session
	execName string
	execArgs []string
}

// Target returns the normalized execution target — kind plus id, so an
// ssh audit row records WHICH profile it ran against, not just "ssh".
func (p *SpawnPlan) Target() string {
	if p == nil || p.rec == nil {
		return ""
	}
	return p.rec.Target.String()
}

// AuditArgv is the exact argv the execution target receives for this
// plan. Locally that is the literal exec.Command argv after placement
// wrapping; for ssh it is the structured remote argv — the wire's single
// command string is only ever the fixture-tested quoting composition of
// exactly these elements (§08), so recording them records the truth.
func (p *SpawnPlan) AuditArgv() []string {
	if p == nil || p.rec == nil {
		return nil
	}
	if p.rec.Target.Kind == "ssh" {
		return append([]string(nil), p.rec.Argv...)
	}
	if p.execName == "" {
		return nil
	}
	out := append([]string{p.execName}, p.execArgs...)
	return append([]string(nil), out...)
}

// PlanSpawn validates and normalizes a spawn without touching the DB or
// a process. The cap check deliberately stays in SpawnPlanned: it must be
// atomic with the row insert, not part of a plan that may sit unused.
func (m *Manager) PlanSpawn(req domain.SpawnRequest) (*SpawnPlan, error) {
	tgt := domain.ParseTarget(req.Target)
	if tgt.Kind == "" {
		tgt.Kind = "local"
	}
	if tgt.Kind != "local" && tgt.Kind != "ssh" {
		// docker and every unknown kind stay unsupported here — refuse
		// before the row exists; spawning would only mint a dead error row
		// or misreport caller-fixable input as an internal failure.
		return nil, fmt.Errorf("%w: %s", ErrTargetUnsupported, tgt.Kind)
	}
	var sshProfile *gen.SshProfile
	if tgt.Kind == "ssh" {
		// The profile must exist at plan time — spawning into a missing
		// profile is a client error, never a dead session row. target_id
		// on the row is the profile id exactly as §08 specifies.
		if m.sshConn == nil {
			return nil, errors.New("ssh transport not wired")
		}
		pid, err := strconv.ParseInt(tgt.ID, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: ssh target id %q", ErrTargetUnsupported, tgt.ID)
		}
		row, err := m.q.GetSSHProfile(context.Background(), pid)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("%w: ssh profile %s", ErrTargetUnknown, tgt.ID)
			}
			return nil, err
		}
		sshProfile = &row
	}
	shell := req.Shell
	if shell == "" && sshProfile != nil && sshProfile.Shell != "" {
		// The per-profile override is the operator's statement of the
		// remote shell — it outranks every daemon-side default because
		// the daemon's local paths mean nothing on the remote host.
		shell = sshProfile.Shell
	}
	if shell == "" && tgt.Kind != "ssh" {
		shell = m.cfg.DefaultShell
	}
	if shell == "" {
		// /bin/sh is the POSIX floor — present on any remote the protocol
		// can reach. Remote shell truth is the operator's to declare via
		// spawn shell or the profile override.
		shell = "/bin/sh"
	}
	// Direct command spawns (manifest execute, launch profile) record the
	// executable as the row's shell — honest about what the PTY runs.
	// A Wrap request execs argv inside that login shell instead, so the
	// record's shell is the wrapper (the agent surfaces as its fg job).
	cmdArgv := wrapArgv(req.Wrap, req.Argv)
	if len(cmdArgv) > 0 {
		shell = cmdArgv[0]
	}
	envPairs, err := envOverlay(req.Env)
	if err != nil {
		return nil, err
	}
	// When the child execs on this daemon's PATH the missing-binary case
	// is knowable up front: fail before the session row exists so a bad
	// profile/argv answers 400 instead of a dead `error` row + 500.
	// Sudo/nsenter targets resolve in the remote env — skip the check.
	// SSH targets resolve remotely too: the remote PATH is unknowable at
	// plan time, and a missing binary surfaces honestly as the remote
	// exit — exactly as a plain ssh invocation would report it.
	if tgt.Kind == "local" && m.resolvesLocally() {
		bin := shell
		if len(cmdArgv) > 0 {
			bin = cmdArgv[0]
		}
		if _, err := exec.LookPath(bin); err != nil {
			return nil, fmt.Errorf("%w: %s", ErrExecutable, bin)
		}
	}
	cols, rows := req.Cols, req.Rows
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	// The PTY size casts to uint16 and cols×rows allocates screen cells —
	// clamp at the sink so every spawn route (HTTP bounds-checks its own
	// inputs, internal callers don't) stays inside the session budget.
	if cols > maxPTYCols {
		cols = maxPTYCols
	}
	if rows > maxPTYRows {
		rows = maxPTYRows
	}
	name := req.Name
	if r := []rune(name); len(r) > maxSessionName {
		name = string(r[:maxSessionName])
	}
	cwd := req.Cwd
	if cwd == "" && tgt.Kind == "local" {
		// The row must record the cwd the child will actually inherit —
		// resolving it after INSERT leaves persisted sessions dishonest.
		cwd = m.defaultCwd()
	}
	// SSH targets keep an empty cwd empty: it means the remote default
	// (the sshd-landing directory), and inventing a local-looking path
	// would record a lie.
	rec := &domain.Session{
		ID:     newID(),
		Name:   name,
		Target: tgt,
		Cwd:    cwd,
		Shell:  shell,
		State:  domain.StateStarting,
		Cols:   cols, Rows: rows,
		Tool:      req.Tool,
		Argv:      append([]string(nil), cmdArgv...),
		ProjectID: req.ProjectID,
		CreatedAt: time.Now().UTC(),
	}
	if tgt.Kind == "ssh" {
		// No local argv composition exists for a remote spawn — the exec
		// channel command is built by the conn quoting layer at open
		// time, never here. Interactive sessions compose their login-shell
		// argv here so env pairs reach them exactly as they do locally:
		// `env K=V …` is honest remote argv either way. The managed env
		// layer (ZDOTDIR/rcfile) is a local-file arrangement and honestly
		// absent remotely.
		if len(cmdArgv) == 0 {
			cmdArgv = []string{shell, "-l"}
		}
		rec.Argv = append([]string(nil), withEnvPairs(cmdArgv, envPairs)...)
		return &SpawnPlan{rec: rec}, nil
	}
	execName, execArgs, err := m.spawnArgv(tgt, rec, cmdArgv, envPairs)
	if err != nil {
		return nil, err
	}
	return &SpawnPlan{
		rec: rec, execName: execName, execArgs: append([]string(nil), execArgs...),
	}, nil
}

// InsertNodeSession persists a node-target session row in `starting` —
// durable intent before dispatch, never a PTY. The node plane owns the
// process truth asynchronously; spawn_result/exit frames advance the row.
// The cap check is atomic with the insert under spawnMu, same as local.
func (m *Manager) InsertNodeSession(ctx context.Context, rec *domain.Session) error {
	m.spawnMu.Lock()
	defer m.spawnMu.Unlock()
	n, err := m.q.CountLiveSessions(ctx)
	if err != nil {
		return err
	}
	if int(n) >= m.cfg.MaxSessions {
		return ErrLimit
	}
	if err := m.q.CreateSession(ctx, gen.CreateSessionParams{
		ID: rec.ID, Name: rec.Name,
		TargetKind: rec.Target.Kind, TargetID: rec.Target.ID,
		Cwd: rec.Cwd, Shell: rec.Shell,
		State: string(rec.State), Cols: int64(rec.Cols), Rows: int64(rec.Rows),
		Tool: rec.Tool, Argv: argvJSON(rec.Argv), ProjectID: nullProjectID(rec.ProjectID),
	}); err != nil {
		return err
	}
	_ = m.q.LogSessionState(ctx, gen.LogSessionStateParams{
		SessionID: rec.ID, State: string(domain.StateStarting)})
	return nil
}

// Spawn creates the DB row then the PTY. Called only via broker.Execute
// in production; tests may use this convenience wrapper directly.
func (m *Manager) Spawn(ctx context.Context, req domain.SpawnRequest) (*domain.Session, error) {
	plan, err := m.PlanSpawn(req)
	if err != nil {
		return nil, err
	}
	return m.SpawnPlanned(ctx, plan)
}

// SpawnPlanned executes one validated plan. spawnMu makes the cap check
// atomic with the row insert — without it two racing spawns both pass
// CountLiveSessions and overshoot MaxSessions.
func (m *Manager) SpawnPlanned(ctx context.Context, plan *SpawnPlan) (*domain.Session, error) {
	if plan == nil || plan.rec == nil {
		return nil, errors.New("nil spawn plan")
	}
	m.spawnMu.Lock()
	defer m.spawnMu.Unlock()
	n, err := m.q.CountLiveSessions(ctx)
	if err != nil {
		return nil, err
	}
	if int(n) >= m.cfg.MaxSessions {
		return nil, ErrLimit
	}
	rec := plan.rec
	cols, rows := rec.Cols, rec.Rows
	if err := m.q.CreateSession(ctx, gen.CreateSessionParams{
		ID: rec.ID, Name: rec.Name,
		TargetKind: rec.Target.Kind, TargetID: rec.Target.ID,
		Cwd: rec.Cwd, Shell: rec.Shell,
		State: string(rec.State), Cols: int64(cols), Rows: int64(rows),
		Tool: rec.Tool, Argv: argvJSON(rec.Argv), ProjectID: nullProjectID(rec.ProjectID),
	}); err != nil {
		return nil, err
	}
	// The append-only log starts at `starting` — every state a session
	// entered is in session_state_log, not just the detected ones.
	_ = m.q.LogSessionState(ctx, gen.LogSessionStateParams{
		SessionID: rec.ID, State: string(domain.StateStarting)})
	ps, err := m.spawn(ctx, plan)
	if err != nil {
		// A failed spawn is already terminal even though no process ever
		// existed: keep ended_at and the absorbing-terminal invariant exact,
		// with a NULL exit code because inventing one would lie.
		_ = m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
			State: string(domain.StateError), ExitCode: sql.NullInt64{}, ID: rec.ID})
		// A failed spawn is still a state transition the operator needs
		// explained — trust refusal, missing binary, unreachable host.
		// Transport errors never carry secret material (conn package
		// discipline), so the message itself is the honest evidence.
		_ = m.q.LogSessionState(ctx, gen.LogSessionStateParams{
			SessionID: rec.ID, State: string(domain.StateError),
			Evidence: sql.NullString{String: err.Error(), Valid: true}})
		rec.State = domain.StateError
		// Snapshot semantics even here: the returned record is always a
		// copy the caller owns, never the session-live object.
		out := *rec
		return &out, fmt.Errorf("spawn: %w", err)
	}
	rec.State = domain.StateWorking
	_ = m.setState(ctx, rec.ID, domain.StateWorking, "", "", "")
	// Remote process detection tracking MUST precede the live insert:
	// untrack happens in close(), and any ordering where close can run
	// first (a kill racing the insert, an instant process death) would
	// strand a dead session's registration — the profile would then be
	// scraped forever. Track-then-publish makes untrack ordered after
	// track on every path.
	if rec.Target.Kind == "ssh" {
		if pid, perr := strconv.ParseInt(rec.Target.ID, 10, 64); perr == nil {
			m.scrape.track(pid, rec.ID, rec.Argv)
		}
	}
	m.mu.Lock()
	m.live[rec.ID] = ps
	m.mu.Unlock()
	if rec.Tool != "" {
		m.reg.prebind(rec.ID, rec.Tool)
	}
	m.reg.watch(ps) // detection consumer starts with the PTY
	ps.start()      // goroutines launch only once the session is reachable
	m.events.Pub(Event{Type: "session.added", Session: ps.Rec()})
	// The returned record must be the copy primitive, not plan.rec: the
	// registry mutates the live record's State/ExitCode under ps.mu from
	// its own goroutine, and a handler JSON-encoding the live object
	// races those writes — the exact data race the detector caught in
	// the SSH soak (SpawnPlanned response vs setRecState). Rec() copies
	// under the lock; what the caller gets is an honest snapshot of the
	// record at spawn-return time.
	return ps.Rec(), nil
}

// onExitTransportDead is the §08 honest-death path: the SSH transport
// dropped underneath a live session, and no reconnect-and-respawn exists
// to save it (ADR-012). The session transitions to error with the
// evidence the operator needs — never an invented exit code, never a
// silent resurrection. Client resync semantics are unchanged: the ring
// and scrollback survive for inspection exactly like a local error.
func (m *Manager) onExitTransportDead(s *ptySession) {
	m.mu.Lock()
	delete(m.live, s.rec.ID)
	m.mu.Unlock()
	fgName := m.reg.fgName(s.rec.ID)
	prevSt := m.reg.lastState(s.rec.ID)
	fgTool, _ := m.reg.Bound(s.rec.ID)
	m.reg.unwatch(s.rec.ID)
	ctx := context.Background()
	st := domain.StateError
	ec := sql.NullInt64{} // no honest exit code exists — the column stays null
	_ = m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
		State: string(st), ExitCode: ec, ID: s.rec.ID})
	_ = m.setState(ctx, s.rec.ID, st, "", "", "ssh transport lost")
	s.mu.Lock()
	s.rec.State = st
	s.mu.Unlock()
	s.notifyState(StateUpdate{State: st, At: time.Now()})
	m.events.Pub(Event{Type: "session.exited", SessionID: s.rec.ID, Session: s.Rec()})
	m.events.Pub(Event{Type: "agent.state", SessionID: s.rec.ID, Process: fgName, Tool: fgTool, State: string(st)})
	// The alert row has no evidence channel — the evidence lives in the
	// state log entry above, which is where §03 says transitions carry it.
	m.alert(s.rec.ID, fgName, prevSt, st, "", "")
}

// onExitTerminated records an operator-initiated remote termination when
// the channel close produces no real exit status. The truthful shape is
// `ended` with a NULL exit code — never `error` plus `ssh transport lost`,
// which would make a deliberate operator act indistinguishable from
// partition death. When real sshd does return a signal-derived status, the
// normal exit path preserves that code instead; both paths share the same
// state/evidence and neither is an alert transition.
func (m *Manager) onExitTerminated(s *ptySession) {
	m.mu.Lock()
	delete(m.live, s.rec.ID)
	m.mu.Unlock()
	fgName := m.reg.fgName(s.rec.ID)
	fgTool, _ := m.reg.Bound(s.rec.ID)
	m.reg.unwatch(s.rec.ID)
	ctx := context.Background()
	st := domain.StateEnded
	ec := sql.NullInt64{} // channel close carries no honest exit status
	_ = m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
		State: string(st), ExitCode: ec, ID: s.rec.ID})
	_ = m.setState(ctx, s.rec.ID, st, "", "", "terminated by operator")
	s.mu.Lock()
	s.rec.State = st
	s.rec.ExitCode = nil
	s.mu.Unlock()
	s.notifyState(StateUpdate{State: st, At: time.Now()})
	m.events.Pub(Event{Type: "session.exited", SessionID: s.rec.ID, Session: s.Rec()})
	m.events.Pub(Event{Type: "agent.state", SessionID: s.rec.ID, Process: fgName, Tool: fgTool, State: string(st)})
}

// Attach returns the live PTY for a session id.
func (m *Manager) Attach(id string) (*ptySession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.live[id]
	if !ok {
		return nil, ErrNotFound
	}
	return s, nil
}

// processEvidenceEdges admits one scrape-published binding edge into the
// authorized detection pipeline. The scrape is the expensive remote probe;
// this fanout only wakes sessions whose cached foreground truth changed,
// so a waiting prompt emitted before the next scrape is not stranded until
// unrelated output arrives.
func (m *Manager) processEvidenceEdges(sessionIDs []string) {
	for _, id := range sessionIDs {
		s, err := m.Attach(id)
		if err != nil || s.gt == nil {
			continue
		}
		s.gt.RequestProcessEvidence()
	}
}

// ForegroundProcess resolves a live session's foreground process —
// task 2.02's binder output, consumed by the adapter slot on gate ticks.
func (m *Manager) ForegroundProcess(id string) (proc.Info, error) {
	s, err := m.Attach(id)
	if err != nil {
		return proc.Info{}, err
	}
	return s.Foreground()
}

func (m *Manager) List(ctx context.Context) ([]domain.Session, error) {
	rows, err := m.q.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.Session, 0, len(rows))
	for _, r := range rows {
		out = append(out, m.rowToSession(r))
	}
	return out, nil
}

func (m *Manager) Get(ctx context.Context, id string) (*domain.Session, error) {
	r, err := m.q.GetSession(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	s := m.rowToSession(r)
	return &s, nil
}

func (m *Manager) Rename(ctx context.Context, id, name string) error {
	if err := m.q.UpdateSessionName(ctx, gen.UpdateSessionNameParams{Name: name, ID: id}); err != nil {
		return err
	}
	m.events.Pub(Event{Type: "session.changed", SessionID: id})
	return nil
}

// Kill terminates the process — SIGTERM, a grace window for the child to
// save state, then SIGKILL (§03 lifecycle). The row stays: onExit marks
// it `ended` so its session_state_log history survives (broker action,
// audited by caller; DELETE on a live session lands here).
func (m *Manager) Kill(ctx context.Context, id string) error {
	m.mu.Lock()
	s, ok := m.live[id]
	m.mu.Unlock()
	if !ok {
		return nil
	}
	s.terminate()
	return nil
}

// Delete hard-removes a finished session row + its state log (FK
// cascade) + its persisted scrollback file. Live sessions refuse —
// terminate first (invalid_transition).
func (m *Manager) Delete(ctx context.Context, id string) error {
	m.mu.Lock()
	_, live := m.live[id]
	m.mu.Unlock()
	if live {
		return ErrStillLive
	}
	if err := m.q.DeleteSession(ctx, id); err != nil {
		return err
	}
	_ = os.Remove(m.scrollbackPath(id))
	_ = os.Remove(m.scrollbackPath(id) + ".seq")
	return nil
}

// PurgeLog clears only the session's session_state_log history — the
// row + persisted scrollback stay (DELETE /{id}/log semantics).
func (m *Manager) PurgeLog(ctx context.Context, id string) error {
	return m.q.DeleteSessionLog(ctx, id)
}

// ClearFinished hard-removes every finished row (done/error/ended) +
// logs. Returns the deleted ids so callers can fan out session.removed.
func (m *Manager) ClearFinished(ctx context.Context) ([]string, error) {
	rows, err := m.q.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range rows {
		if IsFinished(domain.SessionState(r.State)) {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return ids, nil
	}
	// Delete only the ids observed finished. A broad state-based DELETE can
	// catch a session that exits in the list→delete window; that row would
	// vanish without scrollback cleanup or a session.removed fanout. Finished
	// states are terminal, so exact-id deletion cannot race back to life.
	var deleted []string
	for _, id := range ids {
		if err := m.q.DeleteSession(ctx, id); err != nil {
			return deleted, err
		}
		deleted = append(deleted, id)
		_ = os.Remove(m.scrollbackPath(id))
		_ = os.Remove(m.scrollbackPath(id) + ".seq")
	}
	return deleted, nil
}

// IsFinished is the delete-eligible state set — the process is gone.
func IsFinished(st domain.SessionState) bool {
	return st == domain.StateDone || st == domain.StateError || st == domain.StateEnded
}

// scrollbackPath is the persisted output file for a session id —
// {data_dir}/scrollback/{id}. Written once when the PTY's read loop
// ends; removed when the row is deleted.
func (m *Manager) scrollbackPath(id string) string {
	return filepath.Join(m.cfg.DataDir, "scrollback", id)
}

// Scrollback serves retained output: live sessions read the ring;
// finished rows read the persisted file (§03 — restart- and exit-safe).
func (m *Manager) Scrollback(id string) ([]byte, error) {
	if s, err := m.Attach(id); err == nil {
		chunks, _ := s.buf.snapshot()
		var b []byte
		for _, c := range chunks {
			b = append(b, c.data...)
		}
		return b, nil
	}
	if _, err := m.Get(context.Background(), id); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(m.scrollbackPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil // finished row without persisted output — empty
	}
	return data, err
}

// DeadScrollback is the GET-scrollback replay source — finished rows
// keep their output tail as a flat byte stream.
func (m *Manager) DeadScrollback(id string) ([]byte, error) {
	data, err := os.ReadFile(m.scrollbackPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// DeadFrame is one replayable output frame for a finished session —
// original ring seq plus payload.
type DeadFrame struct {
	Seq  uint64
	Data []byte
}

// DeadReplay re-frames the persisted scrollback under the original ring
// seqs recorded in the .seq sidecar. Legacy files without a sidecar
// (written before this format) return ok=false — the caller falls back
// to fresh numbering rather than dropping a reconnecting client's
// replay behind its dedup boundary.
func (m *Manager) DeadReplay(id string) (frames []DeadFrame, ok bool, err error) {
	data, err := os.ReadFile(m.scrollbackPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	meta, err := os.ReadFile(m.scrollbackPath(id) + ".seq")
	if err != nil || len(data) == 0 {
		return []DeadFrame{{Seq: 0, Data: data}}, false, nil
	}
	off := 0
	for _, line := range strings.Split(strings.TrimSpace(string(meta)), "\n") {
		var seq, n uint64
		if _, err := fmt.Sscanf(line, "%d %d", &seq, &n); err != nil || n == 0 {
			return []DeadFrame{{Seq: 0, Data: data}}, false, nil
		}
		if off+int(n) > len(data) {
			return []DeadFrame{{Seq: 0, Data: data}}, false, nil
		}
		frames = append(frames, DeadFrame{Seq: seq, Data: data[off : off+int(n)]})
		off += int(n)
	}
	if off != len(data) {
		// Sidecar/stream mismatch — never trust partial metadata.
		return []DeadFrame{{Seq: 0, Data: data}}, false, nil
	}
	return frames, true, nil
}

// onExit records process exit → done (or error on non-zero).
func (m *Manager) onExit(s *ptySession, code int) {
	m.mu.Lock()
	delete(m.live, s.rec.ID)
	m.mu.Unlock()
	fgName := m.reg.fgName(s.rec.ID)
	prevSt := m.reg.lastState(s.rec.ID)
	fgTool, _ := m.reg.Bound(s.rec.ID)
	m.reg.unwatch(s.rec.ID)
	ctx := context.Background()
	st := domain.StateDone
	ec := sql.NullInt64{Int64: int64(code), Valid: true}
	s.mu.Lock()
	killed := s.killed
	s.mu.Unlock()
	if killed {
		st = domain.StateEnded // deliberate terminate — not an error
	} else if code != 0 {
		st = domain.StateError
	}
	_ = m.q.UpdateSessionExit(ctx, gen.UpdateSessionExitParams{
		State: string(st), ExitCode: ec, ID: s.rec.ID})
	evidence := ""
	if killed {
		// Even when the OS or real sshd reports the signal-derived exit
		// status truthfully, the state log must say why the process ended —
		// the operator's deliberate action — rather than leaving the row to
		// read like an unexplained nonzero exit.
		evidence = "terminated by operator"
	}
	_ = m.setState(ctx, s.rec.ID, st, "", "", evidence)
	s.setRecDone(st, code)
	s.notifyState(StateUpdate{State: st, At: time.Now()})
	m.events.Pub(Event{Type: "session.exited", SessionID: s.rec.ID, Session: s.Rec()})
	// *→done|error is a catalog notify transition — agent.state carries it.
	m.events.Pub(Event{Type: "agent.state", SessionID: s.rec.ID, Process: fgName, Tool: fgTool, State: string(st)})
	if st == domain.StateDone || st == domain.StateError {
		m.alert(s.rec.ID, fgName, prevSt, st, "", "")
	}
}

// alert emits the catalog `alert` frame AND persists the ack-able row —
// §05: the WS frame is the live edge, the alerts table is its history.
// Callers pre-guard on the notify set (waiting|done|error).
// Alert persists one state-edge alert row and emits its live event —
// exported for the node-channel detection projection, which applies the
// same edge discipline centrally.
func (m *Manager) Alert(sessionID, process string, prev, st domain.SessionState, kind domain.WaitKind, conf domain.Confidence) {
	m.alert(sessionID, process, prev, st, kind, conf)
}

func (m *Manager) alert(sessionID, process string, prev, st domain.SessionState, kind domain.WaitKind, conf domain.Confidence) {
	lvl := alertLevel(st)
	tr := transition(prev, st)
	null := func(s string) sql.NullString {
		if s == "" {
			return sql.NullString{}
		}
		return sql.NullString{String: s, Valid: true}
	}
	if err := m.q.CreateAlert(context.Background(), gen.CreateAlertParams{
		SessionID: sessionID, Level: lvl, Transition: tr,
		Process: process, Kind: null(string(kind)), Confidence: null(string(conf)),
	}); err != nil {
		slog.Warn("alert insert", "session", sessionID, "err", err)
	}
	m.events.Pub(Event{Type: "alert", SessionID: sessionID, Level: lvl, Transition: tr})
}

// SetToolIfEmpty persists a detection-bound agent's tool — the node
// projection writes through the same narrow guard local detection uses.
func (m *Manager) SetToolIfEmpty(id, tool string) {
	if err := m.q.SetSessionToolIfEmpty(context.Background(),
		gen.SetSessionToolIfEmptyParams{Tool: tool, ID: id}); err != nil {
		slog.Warn("node tool bind persist", "session", id, "err", err)
	}
}

// SortAgentViews applies the needs-you ranking — shared by the local
// registry path and the server's node-session merge so one ordering
// discipline governs both.
func SortAgentViews(out []AgentView) {
	rank := func(v AgentView) int {
		switch {
		case v.State == domain.StateWaitingForInput && v.Confidence != domain.ConfidenceLow:
			return 0
		case v.State == domain.StateDone || v.State == domain.StateError || v.State == domain.StateEnded:
			return 2
		default:
			return 1
		}
	}
	conf := func(c domain.Confidence) int {
		switch c {
		case domain.ConfidenceHigh:
			return 0
		case domain.ConfidenceMedium:
			return 1
		default:
			return 2
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank(out[i]), rank(out[j])
		if ri != rj {
			return ri < rj
		}
		if ri == 0 {
			if ci, cj := conf(out[i].Confidence), conf(out[j].Confidence); ci != cj {
				return ci < cj
			}
			return out[i].Since.Before(out[j].Since) // oldest wait first
		}
		return out[i].Since.After(out[j].Since) // recent first
	})
}

// AgentView is one row of GET /api/agents — the needs-you surface:
// session identity + bound tool + detected state + live prompt.
// Ref: .teos/sections/05-agent-session-management.md
type AgentView struct {
	Session    *domain.Session     `json:"session"`
	Process    string              `json:"process"`
	Tool       string              `json:"tool,omitempty"`
	PinStatus  string              `json:"pin_status,omitempty"`
	State      domain.SessionState `json:"state"`
	Kind       domain.WaitKind     `json:"kind,omitempty"`
	Confidence domain.Confidence   `json:"confidence,omitempty"`
	Since      time.Time           `json:"since"`
	Prompt     *adapter.Prompt     `json:"prompt,omitempty"`
}

// Pins returns the adapter pin set with live badge status — /api/adapters.
func (m *Manager) Pins() []adapter.AdapterPin {
	out := make([]adapter.AdapterPin, 0, len(m.reg.adapters))
	for _, a := range m.reg.adapters {
		pin := a.Pin()
		pin.Status = m.pins.Status(pin.Tool)
		pin.SeenVersion = m.pins.Seen(pin.Tool)
		out = append(out, pin)
	}
	return out
}

// SyncPins upserts the declared pin set at boot.
func (m *Manager) SyncPins(ctx context.Context) error {
	return m.pins.SyncDeclared(ctx, m.reg.adapters)
}

// SessionContext feeds /api/commands/context/{session_id}: the live
// foreground process name + bound tool as process signals, the session
// cwd for file matching, and the bound tool's pin badge.
func (m *Manager) SessionContext(id string) (procs []string, cwd, tool, pinStatus string, err error) {
	s, err := m.Attach(id)
	if err != nil {
		return nil, "", "", "", err
	}
	cwd = s.Rec().Cwd
	tool, _ = m.reg.Bound(id)
	if fg := m.reg.fgName(id); fg != "" {
		procs = append(procs, fg)
	}
	if tool != "" {
		procs = append(procs, tool)
	}
	return procs, cwd, tool, m.pins.Status(tool), nil
}

// errPinNoVersion is the operational failure recorded when one exact
// probe argv produces no parseable version; it is not exposed to users.
var errPinNoVersion = errors.New("pin probe returned no version")

// SetBroker wires pin probes into the execution broker — version probes
// are daemon-initiated privileged execution and must not run unaudited
// (ADR-004). Each exact argv is check→executed→audited in one call; the
// system principal owns the rows.
func (m *Manager) SetBroker(br *broker.Broker) {
	m.br = br
	m.pins.setExecute(func(tool string) string {
		pl := m.cfg.HostPlacement()
		// the adapter's declared extraction is authoritative here exactly
		// as in the invocation-time measurements — the badge and the gate
		// never disagree about what a version token IS
		pattern := ""
		for _, a := range m.reg.adapters {
			if a.Pin().Tool == tool {
				pattern = a.Pin().VersionPattern
				break
			}
		}
		for _, arg := range []string{"--version", "version"} {
			probeArgv := hostctx.ProbeArgv(pl, pl.Home(), []string{tool, arg})
			if !pl.Nsenter {
				exe := resolvePinProbeExe(pl, tool)
				if exe == "" {
					return "" // no child executed, so there is nothing to audit
				}
				probeArgv = []string{exe, arg}
			}
			if len(probeArgv) == 0 {
				return ""
			}
			op := broker.Op{
				Actor: auth.SystemPrincipal, Action: "adapter.pin_probe", Target: "local",
				Argv: probeArgv, Risk: broker.RiskInformational,
			}
			ver := ""
			err := br.Execute(context.Background(), op, func() error {
				ver = probeVersionArgvPattern(probeArgv, pattern, m.cfg.PinProbeOutputMaxKB*1024)
				if ver == "" {
					return errPinNoVersion
				}
				return nil
			})
			if broker.IsAuditError(err) {
				slog.Warn("pin probe audit write failed", "tool", tool, "err", err)
				return ""
			}
			if ver != "" {
				return ver
			}
		}
		return ""
	})
}

// SetSlashDetect installs the server's slash-command detector — the
// gate event consumer calls it on live sessions when a plausible app
// is foregrounded (a rendered /-menu dirties the screen → quiescence
// fires → detection lands without a client fetch). §04, ADR-007.
// SetSSH wires the SSH transport manager — the same setter-injection
// pattern as the broker/slash hooks, since tests construct managers
// directly. Must be set before any ssh-target spawn is planned.
func (m *Manager) SetSSH(cm *conn.Manager) { m.sshConn = cm }

func (m *Manager) SetSlashDetect(fn func(sessionID, app, cwd string, lines []string)) {
	m.slashDetect = fn
}

// screenLines flattens a screen — scrollback tail (capped) then
// visible rows — the shared read for ScreenText + gate-time slash
// detection. Read-only; nothing writes to the PTY. One atomic frame:
// the per-row locked loop this replaced could tear when a scroll landed
// mid-iteration, feeding detection lines that never coexisted.
func screenLines(scr *screen.Screen) []string {
	const tailRows = 160
	return scr.LinesTail(tailRows)
}

// ScreenText returns the session's visible screen plus the scrollback
// tail as plain lines — the read source for observe-only detection
// (slash-menu scraping, §04). Read-only; nothing writes to the PTY.
func (m *Manager) ScreenText(id string) ([]string, error) {
	s, err := m.Attach(id)
	if err != nil {
		return nil, err
	}
	scr := s.Screen()
	lines := screenLines(scr)
	return lines, nil
}

// Agents returns live sessions in needs-you order: waiting-for-input
// (highest confidence, then longest-waiting), then working states, then
// done/error most-recent-first.
func (m *Manager) Agents() []AgentView {
	m.mu.Lock()
	live := make([]*ptySession, 0, len(m.live))
	for _, s := range m.live {
		live = append(live, s)
	}
	m.mu.Unlock()

	out := make([]AgentView, 0, len(live))
	for _, s := range live {
		u := s.CurrentState()
		tool, _ := m.reg.Bound(s.rec.ID)
		// §05 agent registry: only agent sessions list here — a curated
		// adapter bound (fg-matched or prebound at launch) or a launch
		// profile marking the session. Plain shells/generic detection
		// still get state + prompt cards over WS; they just don't enter
		// the needs-you registry.
		if tool == "" && s.rec.Tool == "" {
			continue
		}
		if tool == "" {
			tool = s.rec.Tool
		}
		v := AgentView{
			Session: s.Rec(), Process: m.reg.fgName(s.rec.ID),
			Tool: tool, State: u.State, Since: u.At,
		}
		if tool != "" {
			v.PinStatus = m.reg.targetPinStatus(s.rec.ID)
		}
		if u.Match != nil {
			v.Kind, v.Confidence, v.Prompt = u.Match.Kind, u.Match.Confidence, u.Match.Prompt
		}
		v.Session.Detached = m.isDetached(v.Session.DetachedAt)
		out = append(out, v)
	}

	// §05 ordering's terminal tail: done/error agent sessions from the
	// last hour. Their detection state is frozen at exit — the row's
	// lifecycle state is the honest label.
	if rows, err := m.q.ListEndedAgentSessions(context.Background()); err == nil {
		liveIDs := map[string]bool{}
		for _, s := range live {
			liveIDs[s.rec.ID] = true
		}
		for _, r := range rows {
			if liveIDs[r.ID] {
				continue
			}
			sess := m.rowToSession(r)
			v := AgentView{Session: &sess, State: domain.SessionState(r.State)}
			if v.Session.EndedAt != nil {
				v.Since = *v.Session.EndedAt
			}
			out = append(out, v)
		}
	}

	// Ref: .teos/AGENTS.md — "never promote a low-confidence wait" —
	// the shared ranking governs local and node-merged lists alike
	SortAgentViews(out)
	return out
}

// onDetached notes last-detach time; the process keeps running.
// Guarded on liveness: a Detach racing session close() must not stamp
// detached_at on a session that's already gone.
func (m *Manager) onDetached(s *ptySession) {
	m.mu.Lock()
	_, live := m.live[s.rec.ID]
	m.mu.Unlock()
	if !live {
		return
	}
	now := time.Now().UTC()
	s.setDetachedAt(now)
	_ = m.q.UpdateSessionDetached(context.Background(),
		gen.UpdateSessionDetachedParams{
			DetachedAt: sql.NullString{String: now.Format(time.RFC3339), Valid: true}, ID: s.rec.ID})
	m.events.Pub(Event{Type: "session.detached", SessionID: s.rec.ID})
}

// clearDetachedDB drops detached_at once a client is attached again —
// the stamp only exists while nobody is watching.
func (m *Manager) clearDetachedDB(id string) {
	if err := m.q.UpdateSessionDetached(context.Background(),
		gen.UpdateSessionDetachedParams{DetachedAt: sql.NullString{}, ID: id}); err != nil {
		slog.Warn("clear detached_at", "session", id, "err", err)
	}
}

// isDetached derives the `detached` overlay flag: nobody attached for
// longer than TU_RECONNECT_WINDOW_S (catalog: flag, not a state).
func (m *Manager) isDetached(at *time.Time) bool {
	return at != nil && time.Since(*at) > time.Duration(m.cfg.ReconnectWindowSec)*time.Second
}

// alertRearm is the dwell a session must hold a non-waiting state
// before its next waiting transition may persist another alert row
// (TU_ALERT_REARM_S) — redraw flaps never re-arm.
func (m *Manager) alertRearm() time.Duration {
	return time.Duration(m.cfg.AlertRearmSec) * time.Second
}

// setStateDetected is the detection pipeline's state write — guarded by
// the absorbing-terminal invariant at the query layer. Returns false
// when the row was already terminal: the scan was in flight across the
// death boundary, and writing would resurrect a dead session. Callers
// must skip the log entry, the memory write, and every emit — a phantom
// transition is worse than a dropped one (§03 state honesty).
// SetStateDetectedNode is the node-channel detection write path — the
// same absorbing-terminal guard local detection gets, consumed with
// node-evaluated truth rather than a local adapter match.
func (m *Manager) SetStateDetectedNode(ctx context.Context, id string, st domain.SessionState, kind, conf, ev string) bool {
	return m.setStateDetected(ctx, id, st, kind, conf, ev)
}

func (m *Manager) setStateDetected(ctx context.Context, id string, st domain.SessionState, kind, conf, ev string) bool {
	n, err := m.q.UpdateSessionStateLive(ctx, gen.UpdateSessionStateLiveParams{State: string(st), ID: id})
	if err != nil || n == 0 {
		return false
	}
	null := func(s string) sql.NullString {
		if s == "" {
			return sql.NullString{}
		}
		return sql.NullString{String: s, Valid: true}
	}
	if err := m.q.LogSessionState(ctx, gen.LogSessionStateParams{
		SessionID: id, State: string(st),
		Kind: null(kind), Confidence: null(conf), Evidence: null(ev)}); err != nil {
		return false
	}
	return true
}

func (m *Manager) setState(ctx context.Context, id string, st domain.SessionState, kind, conf, ev string) error {
	if err := m.q.UpdateSessionState(ctx, gen.UpdateSessionStateParams{State: string(st), ID: id}); err != nil {
		return err
	}
	null := func(s string) sql.NullString {
		if s == "" {
			return sql.NullString{}
		}
		return sql.NullString{String: s, Valid: true}
	}
	return m.q.LogSessionState(ctx, gen.LogSessionStateParams{
		SessionID: id, State: string(st),
		Kind: null(kind), Confidence: null(conf), Evidence: null(ev)})
}

// CloseAll shuts every live PTY — graceful server stop: TERM first,
// one shared grace window, then KILL whatever ignored it. Children
// that exit fast don't cost the wait (done closes as they finish).
func (m *Manager) CloseAll() {
	m.mu.Lock()
	list := make([]*ptySession, 0, len(m.live))
	for _, s := range m.live {
		list = append(list, s)
	}
	m.mu.Unlock()
	for _, s := range list {
		s.terminate()
	}
	deadline := time.After(killGrace)
	for _, s := range list {
		select {
		case <-s.done:
		case <-deadline:
		}
	}
	for _, s := range list {
		_ = s.tio.Kill()
		s.close()
	}
}

func nullProjectID(id string) sql.NullString {
	if id == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: id, Valid: true}
}

func (m *Manager) rowToSession(r gen.Session) domain.Session {
	var ec *int
	if r.ExitCode.Valid {
		v := int(r.ExitCode.Int64)
		ec = &v
	}
	var wid *int64
	if r.WorkspaceID.Valid {
		wid = &r.WorkspaceID.Int64
	}
	var dAt, eAt *time.Time
	if r.DetachedAt.Valid {
		if t, err := time.Parse(time.RFC3339, r.DetachedAt.String); err == nil {
			dAt = &t
		}
	}
	if r.EndedAt.Valid {
		if t, err := time.Parse(time.RFC3339, r.EndedAt.String); err == nil {
			eAt = &t
		}
	}
	cAt, _ := time.Parse(time.RFC3339, r.CreatedAt)
	s := domain.Session{
		ID: r.ID, Name: r.Name,
		Target: domain.Target{Kind: r.TargetKind, ID: r.TargetID},
		Cwd:    r.Cwd, Shell: r.Shell,
		State: domain.SessionState(r.State), ExitCode: ec,
		WorkspaceID: wid, Cols: int(r.Cols), Rows: int(r.Rows),
		CreatedAt: cAt, DetachedAt: dAt, EndedAt: eAt,
		Tool: r.Tool, Argv: argvParse(r.Argv), ProjectID: r.ProjectID.String,
	}
	s.Detached = m.isDetached(dAt)
	return s
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "s_" + hex.EncodeToString(b)
}
