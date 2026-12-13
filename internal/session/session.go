// Ref: .teos/sections/03-session-management.md, .teos/skills/patterns/pty-session-lifecycle.md
// One owned PTY: process, ring buffer, attached client set, exit watch.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/gate"
	"github.com/jedafe/terminu/internal/proc"
	"github.com/jedafe/terminu/internal/screen"
)

// Client is one attached consumer of PTY output. Slow clients drop on a
// full channel — they resync via attach{last_seq} (bounded-buffer contract).
type Client struct {
	C chan []byte
}

// killGrace is how long a deliberate terminate lets the TERM'd child
// clean up (shell history, aider state) before escalating to SIGKILL —
// §03 terminate semantics: TERM → grace → KILL.
const killGrace = 3 * time.Second

// termio is the session's transport seam — the byte plane and process
// lifecycle of one spawned terminal, however the target implements it.
// Local targets wrap exec.Cmd + the PTY master; SSH targets wrap a
// conn.Channel. Everything above this seam — ring, screen model, gate,
// client fan-out, scrollback persistence — is target-blind (§08: the
// attach/detach/resync contract does not depend on the transport).
// exitOutcome is the three-way truth the lifecycle needs. SSH channel
// close is both the operator-termination mechanism and one possible
// symptom of transport death, so a boolean exit/transport split cannot
// represent the operator case honestly.
type exitOutcome int

const (
	exitReal exitOutcome = iota
	exitTransportDead
	exitTerminated
)

type termio interface {
	io.ReadWriter
	// Resize forwards terminal dimensions — SIGWINCH locally, an SSH
	// window-change request remotely.
	Resize(cols, rows int) error
	// Wait blocks for process death. exitReal carries a real exit status
	// (any code); exitTransportDead and exitTerminated both carry no honest
	// exit code — inventing one would lie about how the process ended.
	Wait() (code int, outcome exitOutcome)
	// Terminate asks the process to end. SSH carries no usable signal
	// mechanism, so remotely this is the channel close — the remote
	// process dies with its PTY, and §08 documents the orphan edge.
	Terminate() error
	// Kill forces the end after the grace window. Remote kill is the
	// same channel close — there is no stronger remote mechanism.
	Kill() error
}

// localTermio is the host execution target: a real PTY master plus the
// child process — the behavior every session had before targets existed.
type localTermio struct {
	cmd  *exec.Cmd
	ptmx *os.File
}

func (l *localTermio) Read(p []byte) (int, error)  { return l.ptmx.Read(p) }
func (l *localTermio) Write(p []byte) (int, error) { return l.ptmx.Write(p) }

func (l *localTermio) Resize(cols, rows int) error {
	return pty.Setsize(l.ptmx, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func (l *localTermio) Wait() (int, exitOutcome) {
	err := l.cmd.Wait()
	code := 0
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		code = ee.ExitCode()
		if code < 0 {
			// Go reports signal death as -1 because the kernel wait status
			// has no numeric exit code. Operators need the conventional
			// shell-visible signal status instead of an implementation
			// sentinel: 128+SIGTERM/SIGHUP/SIGKILL, matching what real
			// shells and sshd report through the remote exit-status path.
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				code = 128 + int(ws.Signal())
			}
		}
	}
	return code, exitReal
}

func (l *localTermio) Terminate() error {
	return l.cmd.Process.Signal(syscall.SIGTERM)
}

func (l *localTermio) Kill() error { return l.cmd.Process.Kill() }

// ptySession owns one PTY child until EOF — server-side persistence means
// browser disconnect never reaches the process.
type ptySession struct {
	rec      *domain.Session
	tio      termio
	ptmx     *os.File // non-nil only for local targets — foreground resolution
	buf      *ring
	mu       sync.Mutex
	conns    map[*Client]struct{}
	done     chan struct{} // closed once the session is fully torn down
	readDone chan struct{} // readLoop drained + persisted; close waits on it
	once     sync.Once
	mgr      *Manager

	exitCode int  // set by waitLoop before done closes — read by all clients
	exited   bool // true once cmd.Wait() has returned
	// hasCode distinguishes a real exit code from transport death — eof
	// carries null when no honest code exists, because 0 would lie
	// about a clean exit (the ws catalog contract).
	hasCode bool

	killed bool           // deliberate terminate → onExit lands `ended`, not `error`
	scr    *screen.Screen // §06 headless model — fed in readLoop
	gt     *gate.Gate     // trigger gate — emits scan events on s.done

	stateSubs map[chan StateUpdate]struct{} // per-attach detection transition feeds
	gateDone  chan struct{}                 // closed when the trigger-gate goroutine leaves
}

// StateUpdate is one deduped detection transition for the session socket:
// State always set; Match is the detection result (nil for a bare
// working/undetectable transition or process exit).
// Ref: .teos/conventions/websocket-message-catalog.md (state/prompt/prompt_clear)
type StateUpdate struct {
	State domain.SessionState
	Match *adapter.StateMatch
	At    time.Time // when this state began — wait-age ordering per §05
}

// spawnArgv builds the child argv per local-target mode (ADR-006).
// cmdArgv non-empty is a direct command spawn (manifest execution,
// launch profile): the session execs that argv — no login shell — and
// envPairs ride through `env` so they survive sudo env_reset identically
// on every target path.
func (m *Manager) spawnArgv(t domain.Target, rec *domain.Session, cmdArgv, envPairs []string) (string, []string, error) {
	if t.Kind != "local" {
		return "", nil, errors.New("target kind unsupported in Phase 1: " + t.Kind)
	}
	// Managed shell env crosses via each shell's own mechanism —
	// ZDOTDIR → zsh, -C source → fish, --rcfile → bash — all as argv
	// commands, so sudo env_reset and su can't strip them.
	argv := m.shellArgv(rec.Shell)
	if len(cmdArgv) > 0 {
		argv = cmdArgv
	}
	argv = withEnvPairs(argv, envPairs)
	switch m.cfg.LocalTargetMode {
	case "nsenter":
		user := m.cfg.HostUser
		if user == "" {
			return "", nil, errors.New("TU_HOST_USER is required for nsenter placement")
		}
		// Our PTY lives on the container's devpts; after nsenter -m the
		// session's /dev/tty resolves against the HOST devpts and job
		// control breaks ("cannot set terminal process group"). `script`
		// allocates a fresh pty inside the host namespaces and relays
		// I/O — the inner shell gets a real ctty.
		var inner string
		if rec.Cwd != "" {
			inner = "cd " + shellQuote(rec.Cwd) + " && "
		}
		inner += "exec script -qfc " + shellQuote("exec "+quoteJoin(argv)) + " /dev/null"
		return "nsenter", []string{
			"-t", "1", "-m", "-u", "-i", "-n", "-p",
			"su", user, "-c", inner,
		}, nil
	case "host":
		// Running natively on the host: TU_HOST_USER names the account
		// sessions land as (e.g. the operator's dev user). The service
		// user needs NOPASSWD sudo; sudo keeps our host-devpts ctty so
		// job control stays native — no relay needed (ADR-006 option 1).
		if u := m.cfg.HostUser; u != "" && u != currentUser() {
			// Structured argv end to end: -i would pass the command
			// through the target shell's -c, re-splitting argv elements
			// that contain spaces (fish's `-C source <file>`) and
			// dropping the requested cwd (a login shell always lands in
			// the target home). `-H` fixes HOME. The cwd is applied by a
			// fixed POSIX-sh trampoline after the account switch rather
			// than sudo --chdir: sudo evaluates --chdir before the switch,
			// so a service user cannot traverse the target user's private
			// home even though the target user could. cwd and argv travel
			// as positional parameters — never interpolated into the shell
			// program text — and `"$@"` re-expands them without resplitting.
			// Unlike a self-binary trampoline, this also works when the
			// daemon install path is deliberately not traversable by the
			// target account.
			cwd := rec.Cwd
			if cwd == "" {
				cwd = m.cfg.HostPlacement().Home()
			}
			if cwd == "" {
				cwd = "/"
			}
			argv = hostChdirArgv(cwd, argv)
			sudo := []string{"-n", "-Hu", u, "--"}
			return "sudo", append(sudo, argv...), nil
		}
		return argv[0], argv[1:], nil
	default: // container — plain spawn as the service user
		return argv[0], argv[1:], nil
	}
}

// wrapArgv builds the wrapped command argv for SpawnRequest.Wrap:
// [shell, -lc, quoted-join of argv]. Unwraps passthrough.
func wrapArgv(wrap string, argv []string) []string {
	if wrap == "" || len(argv) == 0 {
		return argv
	}
	return []string{wrap, "-lc", quoteJoin(argv)}
}

// quoteJoin shell-joins an argv for the nsenter inner script — each
// element quoted so spaces survive the one relay that must carry a
// string (nsenter → su -c → script).
func quoteJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = shellQuote(a)
	}
	return strings.Join(parts, " ")
}

// shellArgv builds the interactive invocation for a login shell —
// with the managed env layer when that shell has one.
func (m *Manager) shellArgv(shell string) []string {
	switch filepath.Base(shell) {
	case "zsh":
		if m.env.ZshDir != "" {
			return []string{"env", "ZDOTDIR=" + m.env.ZshDir, shell, "-l"}
		}
	case "fish":
		if m.env.FishFile != "" {
			return []string{shell, "-l", "-C", "source " + m.env.FishFile}
		}
	case "bash":
		if m.env.BashFile != "" {
			// No -l: an interactive LOGIN bash never reads --rcfile
			// (it reads profile files instead), so -l silently
			// dropped the whole managed env. Non-login interactive
			// honors it; the rcfile emulates the profile chain.
			return []string{shell, "--rcfile", m.env.BashFile}
		}
	}
	return []string{shell, "-l"}
}

// argvJSON/argvParse persist the exact spawn argv as a JSON array on
// the session row — never a lossy space-joined rendering (§03).
func argvJSON(argv []string) string {
	if len(argv) == 0 {
		return "[]"
	}
	b, err := json.Marshal(argv)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func argvParse(s string) []string {
	if s == "" || s == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil
	}
	return out
}

// hostChdirArgv carries cwd and command through /bin/sh without shell
// interpolation: the program text is constant, while cwd/argv occupy
// positional parameters. After `shift`, `"$@"` expands each original argv
// element exactly once, including elements containing spaces.
func hostChdirArgv(cwd string, argv []string) []string {
	out := []string{"/bin/sh", "-c", `cd "$1" || exit 126; shift; exec "$@"`, "terminu-host-exec", cwd}
	return append(out, argv...)
}

// withEnvPairs wraps argv in `env K=V …` so assignments survive sudo
// env_reset identically on every target path. An argv already opening
// with env-pairs (zsh's managed ZDOTDIR) merges instead of nesting.
func withEnvPairs(argv, pairs []string) []string {
	if len(pairs) == 0 || len(argv) == 0 {
		return argv
	}
	out := []string{"env"}
	i := 0
	if argv[0] == "env" {
		i = 1
		for i < len(argv) && strings.Contains(argv[i], "=") && !strings.HasPrefix(argv[i], "/") {
			out = append(out, argv[i])
			i++
		}
	}
	out = append(out, pairs...)
	return append(out, argv[i:]...)
}

// envOverlay renders a profile/manifest env map as "K=V" pairs. Keys
// must be valid env names; TU_* is stripped — the daemon-config prefix
// never enters session env by any path (spawn scrub + this overlay).
func envOverlay(env map[string]string) ([]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	if len(env) > 64 {
		return nil, errors.New("env: too many entries")
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		if strings.HasPrefix(k, "TU_") {
			continue
		}
		if !envKey(k) {
			return nil, errors.New("env: invalid name " + k)
		}
		out = append(out, k+"="+v)
	}
	return out, nil
}

func envKey(s string) bool {
	for i, r := range s {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			continue
		}
		if i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return len(s) > 0
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// currentUser resolves the service's own account for the sudo decision.
func currentUser() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

func shellQuote(s string) string {
	return "'" + replaceAll(s, "'", "'\\''") + "'"
}

func replaceAll(s, old, new string) string {
	out := ""
	for {
		i := indexOf(s, old)
		if i < 0 {
			return out + s
		}
		out += s[:i] + new
		s = s[i+len(old):]
	}
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// defaultCwd resolves the home a spawn inherits when the request leaves
// cwd empty. Host/nsenter placement means the session user's home, not
// necessarily the daemon account's; the explicit fallback keeps the row
// truthful even in a minimal container without a passwd home entry.
func (m *Manager) defaultCwd() string {
	if h := m.cfg.HostPlacement().Home(); h != "" {
		return h
	}
	return "/"
}

// spawn starts the PTY and its read/exit loops. The child is deliberately
// NOT tied to the caller's context — server-owned sessions outlive the
// request that created them.
func (m *Manager) spawn(ctx context.Context, plan *SpawnPlan) (*ptySession, error) {
	rec := plan.rec
	if rec.Target.Kind == "ssh" {
		return m.spawnSSH(ctx, plan)
	}
	cmd := exec.Command(plan.execName, plan.execArgs...)
	if m.cfg.LocalTargetMode != "nsenter" {
		// Unset cwd defaults to the service user's home, not the daemon's
		// WorkingDirectory — shells should open where the user lives.
		// A cross-account sudo spawn owns cwd itself through the positional
		// trampoline; setting Dir to a foreign home here would fail before
		// sudo even started.
		sudoing := m.cfg.LocalTargetMode == "host" && m.cfg.HostUser != "" && m.cfg.HostUser != currentUser()
		if !sudoing {
			cmd.Dir = rec.Cwd
		}
	}
	// Child env: daemon config stays daemon-side — TU_* vars are our
	// secrets (admin password, session secret, LLM key); spawning with
	// the full environ would expose them via `env` in every session.
	env := make([]string, 0, len(os.Environ()))
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "TU_") {
			continue
		}
		env = append(env, e)
	}
	cmd.Env = append(env, "TERM=xterm-256color", "COLORTERM=truecolor")
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: uint16(rec.Cols), Rows: uint16(rec.Rows),
	})
	if err != nil {
		return nil, err
	}
	s := &ptySession{
		rec:       rec,
		tio:       &localTermio{cmd: cmd, ptmx: ptmx},
		ptmx:      ptmx,
		buf:       newRing(m.cfg.SessionBufferKB * 1024),
		conns:     map[*Client]struct{}{},
		done:      make(chan struct{}),
		readDone:  make(chan struct{}),
		stateSubs: make(map[chan StateUpdate]struct{}),
		mgr:       m,
		scr:       screen.New(rec.Cols, rec.Rows, m.cfg.ScreenScrollback),
		gt:        gate.New(time.Duration(m.cfg.QuiescenceMS)*time.Millisecond, m.cfg.ScanBottomRows),
		gateDone:  make(chan struct{}),
	}
	return s, nil
}

// start launches the session goroutines. Spawn calls it AFTER the live-map
// insert — if waitLoop ran before the insert, a fast-exiting process would
// delete a not-yet-present key and Spawn would then insert a zombie.
func (s *ptySession) start() {
	go s.readLoop()
	go func() {
		s.gt.Run(s.done, s)
		close(s.gateDone)
	}()
	go s.waitLoop()
}

// readLoop is the single PTY reader: bytes → ring (seq++) → fan-out →
// screen model + gate notify (the §06 detection feed; parsing is not
// detection — adapters only run on gate emits). On exit it persists the
// ring's tail so finished rows keep their output (§03 scrollback).
func (s *ptySession) readLoop() {
	defer close(s.readDone)
	defer s.persistScrollback()
	// Chunk cap is a wire contract, not a performance knob: frames are
	// seq-prefix(8) + payload, and common websocket clients default to a
	// 32 KiB read limit (coder/websocket and others) — a full 32 KiB read
	// would produce frames those clients reject as "message too big".
	// 16 KiB chunks keep every frame comfortably under the limit while
	// batching bulk output efficiently. See websocket-message-catalog.md.
	buf := make([]byte, 16*1024)
	for {
		n, err := s.tio.Read(buf)
		if n > 0 {
			seq := s.buf.append(buf[:n])
			frame := make([]byte, 8+n)
			putU64(frame[:8], seq)
			copy(frame[8:], buf[:n])
			s.broadcast(frame)
			_, _ = s.scr.Write(buf[:n])
			s.gt.NotifyFrame()
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrClosed) {
				slog.Debug("pty read end", "session", s.rec.ID, "err", err)
			}
			return
		}
	}
}

// waitLoop turns process exit into the done|error state + eof event.
// Order matters: the exit code is stored BEFORE close() drops clients so
// every attached socket (split panes included) can read it for eof —
// a consumable channel would hand the code to only the first reader.
// close() also runs before onExit so the registry's done-check in
// bindingFor makes re-binding impossible — a queued gate event consumed
// in that window can't resurrect the bound entry unwatch clears.
func (s *ptySession) waitLoop() {
	code, outcome := s.tio.Wait()
	s.mu.Lock()
	s.exited, s.exitCode, s.hasCode = true, code, outcome == exitReal
	s.mu.Unlock()
	s.close()
	switch outcome {
	case exitTransportDead:
		s.mgr.onExitTransportDead(s)
	case exitTerminated:
		s.mgr.onExitTerminated(s)
	default:
		s.mgr.onExit(s, code)
	}
}

// broadcast fans a frame out to every attached client. A full client
// channel drops that client (it will resync) — never blocks the reader.
func (s *ptySession) broadcast(frame []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		select {
		case c.C <- frame:
		default:
			// Client is behind; drop it so it reconnects+resyncs.
			s.dropLocked(c)
		}
	}
}

func (s *ptySession) dropLocked(c *Client) {
	delete(s.conns, c)
	close(c.C)
}

// AttachClient registers c and snapshots under one critical section —
// a frame can't fall between snapshot and subscription (dedup by seq is
// the client's contract for boundary overlaps). overflowed reports that
// the requested lastSeq fell outside the retained window and the reply
// is a full snapshot, not a replay — the catalog's resync_overflow case.
func (s *ptySession) AttachClient(c *Client, lastSeq uint64) ([]chunk, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec.DetachedAt != nil {
		// Someone's watching again — the detached overlay flag clears.
		s.rec.DetachedAt = nil
		go s.mgr.clearDetachedDB(s.rec.ID)
	}
	s.conns[c] = struct{}{}
	s.gt.Request() // a view opening is an authorized on-demand scan
	// Attach-after-close race: the process may have exited (and close()
	// already dropped every then-attached client) in the window between
	// the registry lookup and this critical section. A client registered
	// now would block forever on a channel nobody ever closes — no eof,
	// no drop, a wedged terminal. Closing its channel immediately lets
	// the pump's exited-check deliver the honest eof frame instead.
	if s.exited {
		s.dropLocked(c)
	}
	if lastSeq == 0 {
		chunks, next := s.buf.snapshot()
		return chunks, next, false
	}
	chunks, next, ok := s.buf.replay(lastSeq)
	if !ok {
		chunks, next = s.buf.snapshot()
		return chunks, next, true
	}
	return chunks, next, false
}

// Detach removes a client — the PTY keeps running.
func (s *ptySession) Detach(c *Client) {
	s.mu.Lock()
	if _, ok := s.conns[c]; ok {
		s.dropLocked(c)
	}
	n := len(s.conns)
	s.mu.Unlock()
	if n == 0 {
		s.mgr.onDetached(s)
	}
}

// Write is client input → PTY (broker-exempt: authorized session bytes).
func (s *ptySession) Write(p []byte) error {
	_, err := s.tio.Write(p)
	return err
}

// Resize propagates SIGWINCH to the PTY child and the screen model.
func (s *ptySession) Resize(cols, rows int) {
	s.mu.Lock()
	s.rec.Cols, s.rec.Rows = cols, rows
	s.mu.Unlock()
	s.scr.Resize(cols, rows)
	_ = s.tio.Resize(cols, rows)
	// Layout changed → the prompt may sit outside the old scan scope.
	// A resize is view-driven → authorized on-demand scan.
	s.gt.Request()
}

// Rec returns a copy of the session record — the struct mutates under
// s.mu (state/cols/rows/exit), so callers never see it mid-write.
func (s *ptySession) Rec() *domain.Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := *s.rec
	return &c
}

func (s *ptySession) setRecState(st domain.SessionState) {
	s.mu.Lock()
	s.rec.State = st
	s.mu.Unlock()
}

func (s *ptySession) setRecDone(st domain.SessionState, code int) {
	s.mu.Lock()
	s.rec.State = st
	s.rec.ExitCode = &code
	s.mu.Unlock()
}

// Foreground resolves the process owning this PTY's foreground group —
// the adapter-binding routing key (spec §2). Read on gate ticks only.
// Remote targets cannot answer without a remote process scrape (6.06);
// the honest answer until then is an error, and detection degrades to
// screen-only — never a guessed binding (§08).
func (s *ptySession) Foreground() (proc.Info, error) {
	if s.ptmx == nil {
		// Remote foreground is the scrape's cached correlation — never a
		// blocking transport read on a gate tick. Absent/ambiguous/stale
		// all degrade to screen-only detection (§08 conservative rule).
		if s.mgr.scrape != nil && s.rec.Target.Kind == "ssh" {
			if pid, err := strconv.ParseInt(s.rec.Target.ID, 10, 64); err == nil {
				return s.mgr.scrape.foreground(pid, s.rec.ID)
			}
		}
		return proc.Info{}, errors.New("foreground resolution unavailable for remote target")
	}
	return proc.Foreground(s.ptmx)
}

// --- gate.Source implementation (read on gate ticks only) ---

// BottomText returns the bottom `rows` rows of the screen model.
func (s *ptySession) BottomText(rows int) string {
	_, h := s.scr.Size()
	y0 := h - rows
	if y0 < 0 {
		y0 = 0
	}
	return s.scr.Text(y0, h)
}

// Cursor returns the model cursor for the cursor-to-input trigger.
func (s *ptySession) Cursor() (x, y int, visible bool) { return s.scr.Cursor() }

// Rows returns the model height.
func (s *ptySession) Rows() int { _, r := s.scr.Size(); return r }

// Screen exposes the headless screen model for detection reads.
func (s *ptySession) Screen() *screen.Screen { return s.scr }

// GateEvents exposes the trigger-gate channel for the adapter runner.
func (s *ptySession) GateEvents() <-chan gate.Event { return s.gt.Events }

// SubscribeState registers one session-WS feed of deduped detection
// transitions. Every attach gets its own feed: splits/two browsers must all
// receive prompt and prompt_clear, not race one shared channel. The feed
// coalesces to the newest transition when a client is behind — detection
// state is a current-value surface, so a stale queued transition is worse
// than no queued transition.
func (s *ptySession) SubscribeState() (<-chan StateUpdate, func()) {
	ch := make(chan StateUpdate, 1)
	s.mu.Lock()
	if s.stateSubs == nil {
		s.stateSubs = make(map[chan StateUpdate]struct{})
	}
	s.stateSubs[ch] = struct{}{}
	s.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			s.mu.Lock()
			if _, ok := s.stateSubs[ch]; ok {
				delete(s.stateSubs, ch)
				close(ch)
			}
			s.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

// CurrentState is the attach-time resync value for the state/prompt
// frames: the registry's last transition, else the record's state.
func (s *ptySession) CurrentState() StateUpdate {
	if u := s.mgr.reg.current(s.rec.ID); u.State != "" {
		return u
	}
	return StateUpdate{State: s.Rec().State}
}

// notifyState pushes a transition to every attached session socket without
// blocking the detector. A full per-attach feed holds a superseded pending
// transition; replace it with the newest one so prompt_clear can't strand
// behind an already-obsolete wait.
func (s *ptySession) notifyState(u StateUpdate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.stateSubs {
		select {
		case ch <- u:
			continue
		default:
		}
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- u:
		default:
		}
	}
}

// Exited reports process finality — for transport death it is true even
// though no exit code exists, which is exactly the distinction the eof
// path needs.
func (s *ptySession) Exited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited
}

// ExitCode reports the process exit code once EOF has fired — readable
// by every attached client, not a consumable (splits all get eof).
func (s *ptySession) ExitCode() *int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.exited || !s.hasCode {
		return nil
	}
	c := s.exitCode
	return &c
}

// terminate runs the §03 shutdown: SIGTERM, a grace window for the child
// to save state, then SIGKILL via the timer goroutine.
func (s *ptySession) terminate() {
	s.mu.Lock()
	s.killed = true
	s.mu.Unlock()
	if err := s.tio.Terminate(); err != nil {
		// Already gone — a hard kill is the honest fallback path.
		_ = s.tio.Kill()
		return
	}
	go func() {
		select {
		case <-s.done: // exited within the grace window
		case <-time.After(killGrace):
			_ = s.tio.Kill()
		}
	}()
}

// setDetachedAt stamps when the session lost its last client — the
// `detached` overlay flag derives from this aging past the reconnect
// window (state catalog: overlay, not a process state).
func (s *ptySession) setDetachedAt(t time.Time) {
	s.mu.Lock()
	s.rec.DetachedAt = &t
	s.mu.Unlock()
}

// persistScrollback writes the retained output tail to
// {data_dir}/scrollback/{id} — the read-only replay source for finished
// rows (GET scrollback + dead-session WS attach). Runs at read end so it
// captures the most drained bytes; the file lives as long as the row.
func (s *ptySession) persistScrollback() {
	if s.mgr == nil {
		return // sessions built outside a Manager (tests) persist nothing
	}
	chunks, _ := s.buf.snapshot()
	if len(chunks) == 0 {
		return
	}
	path := s.mgr.scrollbackPath(s.rec.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		slog.Warn("scrollback persist mkdir", "session", s.rec.ID, "err", err)
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		slog.Warn("scrollback persist open", "session", s.rec.ID, "err", err)
		return
	}
	defer func() { _ = f.Close() }()
	// Sidecar records each chunk's original ring seq + length — dead
	// replay re-frames the flat byte stream under the seqs the client
	// dedups by, so a live-attach-then-death reconnect skips exactly the
	// frames it already rendered (§03 resync contract).
	side, err := os.OpenFile(path+".seq", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		slog.Warn("scrollback seq persist open", "session", s.rec.ID, "err", err)
		return
	}
	defer func() { _ = side.Close() }()
	for _, c := range chunks {
		if _, err := f.Write(c.data); err != nil {
			slog.Warn("scrollback persist write", "session", s.rec.ID, "err", err)
			return
		}
		if _, err := fmt.Fprintf(side, "%d %d\n", c.seq, len(c.data)); err != nil {
			slog.Warn("scrollback seq persist write", "session", s.rec.ID, "err", err)
			return
		}
	}
}

func (s *ptySession) close() {
	s.once.Do(func() {
		// Scrape untracking precedes everything: the channel is dead the
		// moment close begins, and an idle profile must stop being
		// scraped exactly when its last session dies (§08).
		if s.rec.Target.Kind == "ssh" && s.mgr.scrape != nil {
			if pid, err := strconv.ParseInt(s.rec.Target.ID, 10, 64); err == nil {
				s.mgr.scrape.untrack(pid, s.rec.ID)
			}
		}
		close(s.done)
		// Drain first: ptmx.Close would discard bytes the dead child
		// already wrote — closing before readLoop finishes empties the
		// ring (and the persisted scrollback) for fast exits. Bound the
		// wait for a grandchild still holding the slave open.
		select {
		case <-s.readDone:
		case <-time.After(time.Second):
		}
		// The gate reads the same master fd for TIOCGPGRP. close(done) only
		// prevents new ticks — a tick already inside Foreground must finish
		// before Close or the os.File fd state races under -race (and the fd
		// number could be reused underneath the ioctl in production).
		if s.gateDone != nil {
			<-s.gateDone
		}
		_ = s.ptmx.Close()
		s.mu.Lock()
		for c := range s.conns {
			s.dropLocked(c)
		}
		s.mu.Unlock()
	})
}

func putU64(b []byte, v uint64) {
	for i := 0; i < 8; i++ {
		b[i] = byte(v >> (8 * (7 - i)))
	}
}
