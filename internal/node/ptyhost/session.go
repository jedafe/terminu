// Ref: .teos/sections/15-remote-node-daemon.md (Session spawn, Output
// stream truth, Input application truth), .teos/sections/03-session-management.md
// One host-owned PTY session: process, byte ring, screen model, input
// epochs, relay credit state. The host plane is the honest input/output
// boundary — acceptance by the live host is the strongest guarantee a
// remote daemon can make.
package ptyhost

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"

	"github.com/jedafe/terminu/internal/gate"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/screen"
)

// maxPTYCols/maxPTYRows are the protocol dimension ceiling — the same
// 512x256 bound central enforces. The host re-clamps defensively and
// reports applied truth rather than trusting the already-clamped frame.
const (
	maxPTYCols = 512
	maxPTYRows = 256
)

// killGrace is the deliberate-termination grace: TERM to the foreground
// process group, then KILL — the same semantics as local sessions (§03).
const killGrace = 3 * time.Second

// hostSession owns one PTY child until exit. All mutable state is under
// mu except where documented; the read/exit paths are single-goroutine
// owners of their respective truth.
type hostSession struct {
	id     string
	digest string

	cmd  *exec.Cmd
	ptmx *os.File
	ring *byteRing
	scr  *screen.Screen

	mu   sync.Mutex
	cols int
	rows int

	// ioMu serializes ring-append+screen-write in the read pump against
	// gate-time capture+position reads — the detection snapshot's seq is
	// exactly the output frontier its cells reflect, never a skewed pair
	ioMu sync.Mutex

	// detection trigger gate — created at spawn with the propagated
	// central policy; nil for pre-7.06 resurrection paths that carry no
	// detection config (they simply never scan)
	gt       *gate.Gate
	gateDone chan struct{}

	// input epoch state — positions are exact because input writes are
	// applied synchronously in the ordered dispatch loop (see host.go:
	// a blocked write to a non-reading foreground stalls the dispatch
	// goroutine, which is the documented 7.04 flow-control tradeoff).
	inputOpen    bool
	inputEpoch   uint64
	inputSeen    uint64
	inputApplied uint64
	inputFinal   []orderedFinal

	// output relay state — cursor/grant are re-established by every
	// stream_resume; credit is never assumed across a new connection.
	relayOpen       bool
	relayCursor     uint64
	grantUpto       uint64
	pendingSnapshot *pendingSnapshot

	// exit truth
	exited      bool
	outcome     string
	codePresent bool
	code        int
	exitTimeMS  int64
	terminating bool // operator termination in flight
	exitSent    bool

	readDone chan struct{} // readLoop drained — final bytes are in the ring
}

// clampDims applies the protocol ceiling; reported applied dimensions are
// the truth central reconciles against.
func clampDims(cols, rows int) (int, int) {
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	if cols > maxPTYCols {
		cols = maxPTYCols
	}
	if rows > maxPTYRows {
		rows = maxPTYRows
	}
	return cols, rows
}

// resolveShell picks the shell for the interactive empty-argv form:
// empty means the enrolled user's login shell where discoverable, falling
// back to /bin/sh. The daemon runs as the enrolled user, so the passwd
// entry of the current user is the honest source.
func resolveShell(shell string) string {
	if shell != "" {
		return shell
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		return sh
	}
	return "/bin/sh"
}

// buildEnv constructs the child environment: daemon env minus TU_* (daemon
// configuration never enters child environments), overlay with valid
// names minus TU_*, then the forced terminal identity.
func buildEnv(overlay map[string]string) ([]string, error) {
	env := make([]string, 0, len(os.Environ())+len(overlay)+2)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "TU_") {
			continue
		}
		env = append(env, e)
	}
	keys := make([]string, 0, len(overlay))
	for k := range overlay {
		keys = append(keys, k)
	}
	for _, k := range keys {
		if !validEnvName(k) {
			return nil, errors.New("invalid environment name " + k)
		}
		if strings.HasPrefix(k, "TU_") {
			continue
		}
		// operator overlays never weaken the PTY terminal identity
		if k == "TERM" || k == "COLORTERM" {
			continue
		}
		env = append(env, k+"="+overlay[k])
	}
	env = append(env, "TERM=xterm-256color", "COLORTERM=truecolor")
	return env, nil
}

func validEnvName(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			continue
		}
		if i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

// spawnPlan is the validated execution shape derived from the spawn frame.
type spawnPlan struct {
	argv []string
	env  []string
	cwd  string
	cols int
	rows int
}

// planSpawn applies the §15 execution-envelope rules or fails the spawn
// honestly before any mutation.
func planSpawn(sp *hcontrol.Spawn) (*spawnPlan, string) {
	cols, rows := clampDims(sp.Cols, sp.Rows)
	var argv []string
	if len(sp.Argv) == 0 {
		// interactive login shell — structured argv, never a shell string
		argv = []string{resolveShell(sp.Shell), "-l"}
	} else {
		// exact argv, no re-splitting; shell must equal argv[0] — a frame
		// naming a different shell is malformed, never interpreted
		if sp.Shell != "" && sp.Shell != sp.Argv[0] {
			return nil, "malformed"
		}
		argv = append([]string(nil), sp.Argv...)
	}
	env, err := buildEnv(sp.Env)
	if err != nil {
		return nil, "malformed"
	}
	cwd := sp.Cwd
	if cwd == "" {
		// the enrolled user's home — the daemon account's home
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cwd = home
		} else {
			cwd = "/"
		}
	}
	return &spawnPlan{argv: argv, env: env, cwd: cwd, cols: cols, rows: rows}, ""
}

// execPlan creates the PTY and child. Error classes are the registered
// pty_failed/exec_failed vocabulary.
func execPlan(plan *spawnPlan) (*exec.Cmd, *os.File, string) {
	cmd := exec.Command(plan.argv[0], plan.argv[1:]...)
	cmd.Dir = plan.cwd
	cmd.Env = plan.env
	// Setsid+Setctty so the child gets a real controlling terminal and the
	// process group is signalable as a unit — TERM must reach the whole
	// foreground group, matching local-session semantics.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
		Cols: uint16(plan.cols), Rows: uint16(plan.rows),
	})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "no such file") ||
			strings.Contains(err.Error(), "permission") || strings.Contains(err.Error(), "executable") {
			return nil, nil, "exec_failed"
		}
		var execErr *exec.Error
		if errors.As(err, &execErr) {
			return nil, nil, "exec_failed"
		}
		return nil, nil, "pty_failed"
	}
	return cmd, ptmx, ""
}

// applyInput writes one validated in-order input frame synchronously.
// Exactness: inputApplied advances only after the bytes are written to
// the master. A partial write loops; a hard write error means the PTY is
// dying — positions stop advancing honestly rather than pretending.
func (s *hostSession) applyInput(payload []byte) bool {
	for len(payload) > 0 {
		n, err := s.ptmx.Write(payload)
		if err != nil {
			return false
		}
		payload = payload[n:]
	}
	return true
}

// positions is a consistent read of the input truth for inventory/state.
func (s *hostSession) inputPositions() (open bool, epoch, seen, applied uint64, finals []hcontrol.InputFinal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inputOpen, s.inputEpoch, s.inputSeen, s.inputApplied,
		stripFinal(s.inputFinal)
}

// finalizeEpoch closes the open epoch at a transport boundary: positions
// freeze into input_final evidence; no old-epoch frame is ever written
// afterwards because the dispatcher rejects stale epochs before writing.
func (s *hostSession) finalizeEpoch(order uint64) (finalized bool, final hcontrol.InputFinal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inputOpen {
		return false, hcontrol.InputFinal{}
	}
	f := hcontrol.InputFinal{Epoch: s.inputEpoch, Seen: s.inputSeen, Applied: s.inputApplied}
	s.inputFinal = append(s.inputFinal, orderedFinal{
		Epoch: f.Epoch, Seen: f.Seen, Applied: f.Applied, Order: order,
	})
	s.inputOpen = false
	return true, f
}

// stripFinal drops the host-local ordering, yielding exact wire entries.
func stripFinal(in []orderedFinal) []hcontrol.InputFinal {
	out := make([]hcontrol.InputFinal, 0, len(in))
	for _, f := range in {
		out = append(out, hcontrol.InputFinal{Epoch: f.Epoch, Seen: f.Seen, Applied: f.Applied})
	}
	return out
}

// ackInputFinal drops finalized evidence through the named epoch — the
// only message letting the host forget it.
func (s *hostSession) ackInputFinal(through uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.inputFinal[:0]
	for _, f := range s.inputFinal {
		if f.Epoch > through {
			kept = append(kept, f)
		}
	}
	s.inputFinal = kept
}

// exitTruth records process death exactly once.
func (s *hostSession) recordExit(outcome string, codePresent bool, code int) {
	s.mu.Lock()
	if s.exited {
		s.mu.Unlock()
		return
	}
	s.exited = true
	s.outcome = outcome
	s.codePresent = codePresent
	s.code = code
	s.exitTimeMS = time.Now().UnixMilli()
	s.mu.Unlock()
}

// snapshotPositions reports ring truth.
func (s *hostSession) positions() (base, next uint64) {
	return s.ring.positions()
}
