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
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
	"github.com/jedafe/terminu/internal/proc"
)

// probePin is one exact-executable pin evidence entry — keyed to the
// target identity, in-memory only: node restart invalidates by
// construction, executable path change keys differently, foreground
// rebinding re-resolves. Absent evidence causes a bounded re-probe.
type probePin struct {
	tool       string
	executable string
	ident      string   // inode identity the measurement belongs to — dev:ino:size:mtime-ns
	pid        int      // the process whose proc-exe the probe executes — re-verified at execution time
	argvShape  []string // exact licensed argv — execution never exceeds it
	constraint string   // declared adapter pin constraint — verification is satisfaction, not mere presence
	pattern    string   // adapter-declared version extraction — empty means first-token default
	sessionID  string   // the binding edge that initiated licensing
	status     string   // unknown | requested | verified | unverified | input_verified... initially verified/unverified
	version    string
	probeID    string // in-flight idempotence key
	denied     bool
	// failedTransient marks a probe that never produced a measurement —
	// timeout, spawn failure, unparseable output — distinct from a
	// constraint-evaluated unverified, which is eternal truth per inode.
	// Transient failures retry after the cooldown; licensing denials and
	// evaluated constraints never do.
	failedTransient bool
	failedAt        time.Time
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

func probeKey(tool, ident string) string { return tool + "\x00" + ident }

// probeRetryCooldown bounds transient-failure retries — the same shape
// as central's pin probe retry interval. Constraint-evaluated truth is
// eternal per inode and never re-probes; a measurement that never
// happened is not truth and must not be permanent either.
const probeRetryCooldown = 5 * time.Minute

// resolveTargetExeIdentity is the probe machinery's proc identity
// resolution — the shared kernel-inode form: the probe executable is
// /proc/<pid>/exe itself, which the kernel resolves to the original
// inode even when the on-disk binary was replaced or deleted underneath
// the running process. The identity carries size+mtime so inode-number
// reuse after the original inode's release cannot collide accidentally,
// and a restarted/upgraded tool keys differently so evidence never
// outlives the binary it measured. An unresolvable candidate makes pin
// status unknown rather than target-incorrect.
func resolveTargetExeIdentity(pid int) (procExe, ident string, ok bool) {
	return proc.ExeIdentity(pid)
}

// ensureProbe starts the licensing flow for one bound adapter's exact
// executable — no-op when evidence exists or a probe is already in
// flight. Re-probe after failure is bounded by the adapter-bind cadence:
// each NEW gate-triggered bind may retry once the previous probe closed.
func (c *Control) ensureProbe(sessionID, tool, constraint, pattern string, pid int) {
	exe, ident, ok := resolveTargetExeIdentity(pid)
	if !ok {
		return // unverifiable candidate — pin stays honestly unknown
	}
	key := probeKey(tool, ident)

	c.probes.mu.Lock()
	if p, ok := c.probes.pins[key]; ok {
		retriable := p.failedTransient && p.probeID == "" && !p.denied && time.Since(p.failedAt) >= probeRetryCooldown
		if !retriable {
			if p.status != "unknown" || p.probeID != "" || p.denied {
				c.probes.mu.Unlock()
				return
			}
		} else {
			delete(c.probes.pins, key) // the retry registers fresh below
		}
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	pid2 := "prb_" + hex.EncodeToString(b)
	p := &probePin{tool: tool, executable: exe, ident: ident, pid: pid, argvShape: []string{exe, "--version"}, constraint: constraint, pattern: pattern, sessionID: sessionID, status: "unknown", probeID: pid2}
	c.probes.pins[key] = p
	c.probes.inFlight++
	c.probes.mu.Unlock()

	// the exact version argv — initial permitted shapes are the two pin
	// forms; --version first, matching local probe order. The executable
	// is the proc-exe itself: the kernel resolves the running inode even
	// across replacement/deletion, so the measurement is always of the
	// binary the process actually runs.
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
	// execution happens a licensing round trip after the request — the
	// process may have died and its pid been reused underneath the wait.
	// Re-stat the proc-exe and refuse the measurement unless the inode
	// identity is exactly the one the pin will key to: a mismatched probe
	// is a failed probe, never a measurement of the wrong binary.
	version, outcome, errClass := "", "failed", "target_changed"
	if _, identNow, ok := resolveTargetExeIdentity(target.pid); ok && identNow == target.ident {
		version, outcome, errClass = c.executeProbe(argv, target.pattern)
		// The pre-check alone cannot close the race: the target may exit
		// and its pid may be recycled while the measurement child runs.
		// Re-resolve after execution as well; only identity stable across
		// the whole measurement window is evidence for this pin key.
		if _, identAfter, ok := resolveTargetExeIdentity(target.pid); !ok || identAfter != target.ident {
			version, outcome, errClass = "", "failed", "target_changed"
		}
	}
	c.probes.mu.Lock()
	if target.status == "unknown" {
		if outcome == "ok" {
			// constraint-evaluated truth — verified or unverified, either
			// way eternal per inode: the same binary always measures the
			// same version
			target.status = adapter.PinStatus(target.constraint, version)
			target.version = version
			target.failedTransient = false
		} else {
			// no measurement happened at all — transient, retriable after
			// the cooldown, never the eternal truth constraint evaluation is
			target.status = "unverified"
			target.failedTransient = true
			target.failedAt = time.Now()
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
func (c *Control) executeProbe(argv []string, pattern string) (version, outcome, errClass string) {
	if len(argv) != 2 {
		return "", "failed", "shape_invalid"
	}
	ctx, cancel := context.WithTimeout(context.Background(),
		time.Duration(c.cfg.ProbeTimeoutS)*time.Second)
	cmd := exec.CommandContext(ctx, argv[0], argv[1])
	// strict minimal environment — only basic home/user/locale truth
	// survives; daemon service secrets never enter a probe child, and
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
	if int64(len(out)) > cap {
		return "", "failed", "version_unparseable" // overflow is corrupt evidence, never a truncated measurement
	}
	if v := adapter.ExtractVersion(string(out), pattern); v != "" {
		return v, "ok", ""
	}
	return "", "failed", "version_unparseable"
}

// probePinStatus reports target-correct pin truth for one tool — the
// detection metadata pin status. Session/runtime evidence only: nothing
// durable, nothing reused across restart. The lookup is inode-keyed:
// evidence belongs to the exact binary the foreground process runs,
// never to a path other processes may have been measured through.
func (c *Control) probePinStatusForExe(tool string, pid int) (string, bool) {
	_, ident, ok := resolveTargetExeIdentity(pid)
	if !ok {
		return "unknown", true
	}
	c.probes.mu.Lock()
	defer c.probes.mu.Unlock()
	if p, ok := c.probes.pins[probeKey(tool, ident)]; ok {
		return p.status, true
	}
	return "unknown", true
}

// pinStatusByTool resolves target-correct pin status for one tool at one
// invocation-time foreground pid — the caller supplies the pid because
// invocation-time evidence is the entire point: a cached pipeline
// foreground would reintroduce exactly the staleness tearing the
// invocation chain exists to eliminate. Unknown when the target
// executable is unverifiable.
func (c *Control) pinStatusByTool(tool string, pid int) string {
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
