// Ref: .teos/sections/15-remote-node-daemon.md (Probe execution is
// licensed, never ambient). Node-control probes exact target executables
// only under a central permit — single-use, channel-incarnation scoped.
// Execution is structured argv with bounded timeout/output, a scrubbed
// environment, and no shell; the result is parsed version/status class,
// never raw output.
package nctrl

import (
	"context"

	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// probePin is one exact-executable pin evidence entry — keyed to the
// target identity, in-memory only: node restart invalidates by
// construction, executable path change keys differently, foreground
// rebinding re-resolves. Absent evidence causes a bounded re-probe.
type probePin struct {
	tool       string
	executable string
	argvShape  []string // exact licensed argv — execution never exceeds it
	constraint string   // declared adapter pin constraint — verification is satisfaction, not mere presence
	sessionID  string   // the binding edge that initiated licensing
	status     string   // unknown | requested | verified | unverified | input_verified... initially verified/unverified
	version    string
	probeID    string // in-flight idempotence key
	denied     bool
}

// probeState is the control-wide probe/pin machinery.
type probeState struct {
	mu       sync.Mutex
	pins     map[string]*probePin // key: tool + "\x00" + executable
	inFlight int
}

func newProbeState() *probeState {
	return &probeState{pins: map[string]*probePin{}}
}

func probeKey(tool, exe string) string { return tool + "\x00" + exe }

// probeVersionRe reads the first X.Y(.Z) token — the same shape central's
// local probes extract.
var probeVersionRe = regexp.MustCompile(`\d+\.\d+(?:\.\d+)?`)

// resolveTargetExe reads the target process executable truth through
// procfs — never a second PATH lookup. An unresolvable candidate makes
// pin status unknown rather than target-incorrect.
func resolveTargetExe(pid int) string {
	if pid == 0 {
		return ""
	}
	exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil || exe == "" {
		return ""
	}
	// a deleted binary carries the " (deleted)" suffix — no honest probe
	// target exists for it
	if strings.HasSuffix(exe, " (deleted)") {
		return ""
	}
	return exe
}

// ensureProbe starts the licensing flow for one bound adapter's exact
// executable — no-op when evidence exists or a probe is already in
// flight. Re-probe after failure is bounded by the adapter-bind cadence:
// each NEW gate-triggered bind may retry once the previous probe closed.
func (c *Control) ensureProbe(sessionID, tool, constraint string, pid int) {
	exe := resolveTargetExe(pid)
	if exe == "" {
		return // unverifiable candidate — pin stays honestly unknown
	}
	key := probeKey(tool, exe)

	c.probes.mu.Lock()
	if p, ok := c.probes.pins[key]; ok {
		if p.status != "unknown" || p.probeID != "" || p.denied {
			c.probes.mu.Unlock()
			return
		}
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	pid2 := "prb_" + hex.EncodeToString(b)
	p := &probePin{tool: tool, executable: exe, argvShape: []string{exe, "--version"}, constraint: constraint, sessionID: sessionID, status: "unknown", probeID: pid2}
	c.probes.pins[key] = p
	c.probes.inFlight++
	c.probes.mu.Unlock()

	// the exact version argv — initial permitted shapes are the two pin
	// forms; --version first, matching local probe order
	c.emitMachine(&ncontrol.ProbeRequest{
		Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TProbeRequest},
		ProbeID:    pid2,
		SessionID:  sessionID,
		Tool:       tool,
		Executable: exe,
		ArgvShape:  []string{exe, "--version"},
		Reason:     "pin_verify",
	})
}

// onProbePermit consumes the single-use license — executes exactly the
// permitted argv with bounded timeout/output, scrubbed env, no shell.
func (c *Control) onProbePermit(f *ncontrol.ProbePermit) {
	c.probes.mu.Lock()
	var target *probePin
	for _, p := range c.probes.pins {
		if p.probeID == f.ProbeID {
			target = p
			break
		}
	}
	c.probes.mu.Unlock()
	if target == nil {
		return // permit for a forgotten/superseded probe — never execute
	}

	argv := append([]string(nil), target.argvShape...)
	if len(argv) == 0 {
		argv = []string{target.executable, "--version"}
	}
	version, outcome, errClass := c.executeProbe(argv)
	c.probes.mu.Lock()
	if target.status == "unknown" {
		if outcome == "ok" {
			target.status = adapter.PinStatus(target.constraint, version)
			target.version = version
		} else {
			target.status = "unverified"
		}
	}
	consumed := target.probeID
	target.probeID = ""
	c.probes.inFlight--
	c.probes.mu.Unlock()

	c.emitMachine(&ncontrol.ProbeResult{
		Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TProbeResult},
		ProbeID:    consumed,
		SessionID:  target.sessionID,
		Outcome:    outcome,
		Version:    version,
		ErrorClass: errClass,
	})

	// pin edges must propagate promptly: re-evaluate every session bound
	// to the probed tool through the authorized trigger surface, so the
	// detection frame carries the verified status without waiting for
	// output. The probe is per-tool while sessions are per-binding — a
	// sibling that bound during the probe window never initiated anything,
	// and waiting menus produce no output to re-trigger it, so scanning
	// only the initiator would strand the sibling at its pre-proof strip.
	c.det.mu.Lock()
	var sibs []string
	for sid, sd := range c.det.sessions {
		if sd.bound != nil && sd.bound.Pin().Tool == target.tool {
			sibs = append(sibs, sid)
		}
	}
	c.det.mu.Unlock()
	for _, sid := range sibs {
		c.forwardToHost(&hcontrol.ScanRequest{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TScanRequest},
			SessionID: sid,
			Reason:    "pin_verify",
		}, sid)
	}
}

// onProbeDeny records licensing refusal — the pin stays unknown and no
// retry happens until a new binding edge; denial is audit truth, not a
// transient error.
func (c *Control) onProbeDeny(f *ncontrol.ProbeDeny) {
	c.probes.mu.Lock()
	defer c.probes.mu.Unlock()
	for _, p := range c.probes.pins {
		if p.probeID == f.ProbeID {
			p.probeID = ""
			p.denied = true
			c.probes.inFlight--
			return
		}
	}
}

// executeProbe runs exactly the licensed argv under the catalogued
// bounds — never the other registry shape: the permit is shape-specific
// and executing beyond it is unlicensed execution. A tool answering only
// the legacy form honestly reports unparseable under a --version probe;
// parsed version only, raw output never crosses upward.
func (c *Control) executeProbe(argv []string) (version, outcome, errClass string) {
	if len(argv) != 2 {
		return "", "failed", "shape_invalid"
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(c.cfg.ProbeTimeoutS)*time.Second)
	cmd := exec.CommandContext(ctx, argv[0], argv[1])
	// scrubbed minimal environment — TU_* never enters a probe child;
	// PATH is irrelevant because argv[0] is absolute
	env := make([]string, 0, 4)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "TU_") {
			continue
		}
		if strings.HasPrefix(e, "HOME=") || strings.HasPrefix(e, "USER=") || strings.HasPrefix(e, "LANG=") {
			env = append(env, e)
		}
	}
	cmd.Env = env
	cap := int64(c.cfg.ProbeOutputMaxKB * 1024)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw // several CLIs print versions on stderr
	if err := cmd.Start(); err != nil {
		cancel()
		_ = pr.Close()
		return "", "failed", "version_unparseable"
	}
	go func() {
		_ = cmd.Wait()
		_ = pw.Close()
	}()
	out, _ := io.ReadAll(io.LimitReader(pr, cap+1))
	cancel()
	_ = pr.Close()
	if v := probeVersionRe.FindString(string(out)); v != "" {
		return v, "ok", ""
	}
	return "", "failed", "version_unparseable"
}

// probePinStatus reports target-correct pin truth for one tool — the
// detection metadata pin status. Session/runtime evidence only: nothing
// durable, nothing reused across restart.
func (c *Control) probePinStatusForExe(tool string, pid int) (string, bool) {
	exe := resolveTargetExe(pid)
	if exe == "" {
		return "unknown", true
	}
	c.probes.mu.Lock()
	defer c.probes.mu.Unlock()
	if p, ok := c.probes.pins[probeKey(tool, exe)]; ok {
		return p.status, true
	}
	return "unknown", true
}

// pinStatusByTool resolves target-correct pin status for one tool using
// the session's last observed foreground pid — unknown when the target
// executable is unverifiable.
func (c *Control) pinStatusByTool(sid, tool string) string {
	c.det.mu.Lock()
	sd := c.det.sessions[sid]
	var pid int
	if sd != nil && sd.seenProc {
		pid = sd.lastFG.PID
	}
	c.det.mu.Unlock()
	st, _ := c.probePinStatusForExe(tool, pid)
	return st
}

// retransmitProbesAfterReconcile re-sends in-flight probe requests whose
// permit/deny evidence may have died with the previous channel — the
// identical probe ID is the idempotence key, so central returns the
// original decision rather than licensing a second execution.
func (c *Control) retransmitProbesAfterReconcile() {
	c.probes.mu.Lock()
	var reqs []*ncontrol.ProbeRequest
	for _, p := range c.probes.pins {
		if p.probeID == "" {
			continue
		}
		reqs = append(reqs, &ncontrol.ProbeRequest{
			Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TProbeRequest},
			ProbeID:    p.probeID,
			SessionID:  p.sessionID,
			Tool:       p.tool,
			Executable: p.executable,
			ArgvShape:  []string{p.executable, "--version"},
			Reason:     "pin_verify",
		})
	}
	c.probes.mu.Unlock()
	for _, req := range reqs {
		c.emitMachine(req)
	}
}
