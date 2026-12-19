// Ref: .teos/adr/ADR-014-prompt-action-opt-in.md + ADR-015 amendment A2 —
// target-correct prompt-actuation pin evidence. The PATH-resolved adapter
// badge remains informational; machine input bytes may use only evidence
// measured from the binary the foreground process is actually running.
// Local evidence keys by kernel inode exactly like the composer gate.
// SSH evidence is measured on the endpoint through /proc/<pid>/exe with
// before/after stat identity revalidation; because no remote inode read is
// free on a gate scan, its cache is process-scoped and refresh-bounded —
// the initial measurement is target-correct, and every later scan after
// the refresh interval measures again rather than treating a process key
// as eternal binary identity.
package session

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/domain"
	"github.com/jedafe/terminu/internal/proc"
	"golang.org/x/crypto/ssh"
)

type sshTargetPinProcess struct {
	status   string
	version  string
	identity string
	measured bool
	at       time.Time
	busy     bool
}

// targetPinStore owns asynchronous prompt-actuation pin measurements.
// The store is memory-only by design: process/inode evidence is runtime
// truth and must not survive daemon restart as if it were fresh.
type targetPinStore struct {
	mu        sync.Mutex
	localBusy map[string]bool
	ssh       map[string]*sshTargetPinProcess
}

func newTargetPinStore() *targetPinStore {
	return &targetPinStore{
		localBusy: map[string]bool{},
		ssh:       map[string]*sshTargetPinProcess{},
	}
}

func (m *Manager) targetPinSemaphore() chan struct{} {
	max := m.cfg.TargetPinProbeMaxInFlight
	if max <= 0 {
		max = 4
	}
	m.targetPinSemOnce.Do(func() {
		m.targetPinSem = make(chan struct{}, max)
	})
	return m.targetPinSem
}

func (m *Manager) acquireTargetPinSlot() (release func(), ok bool) {
	sem := m.targetPinSemaphore()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, true
	default:
		return nil, false
	}
}

// targetPinStatus answers the actuation pin truth for one exact foreground
// process. With ensure=true it starts one asynchronous target-correct
// measurement when no valid evidence exists; with ensure=false it is a
// pure cache read for emission/resync paths. The answer vocabulary is the
// adapter pin vocabulary; unknown always strips machine bytes.
func (m *Manager) targetPinStatus(tgt domain.Target, pin adapter.AdapterPin, fg proc.Info, ensure bool, done func()) string {
	if fg.PID == 0 || pin.Tool == "" || m.targetPins == nil {
		return adapter.PinUnknown
	}
	switch tgt.Kind {
	case "", "local":
		return m.localTargetPinStatus(pin, fg.PID, ensure, done)
	case "ssh":
		profileID, err := strconv.ParseInt(tgt.ID, 10, 64)
		if err != nil {
			return adapter.PinUnknown
		}
		return m.sshTargetPinStatus(profileID, pin, fg, ensure, done)
	default:
		return adapter.PinUnknown
	}
}

func procPinCacheKey(tool, ident string) string { return tool + "\x00" + ident }

func (m *Manager) localTargetPinStatus(pin adapter.AdapterPin, pid int, ensure bool, done func()) string {
	procExe, ident, ok := proc.ExeIdentity(pid)
	if !ok {
		return adapter.PinUnknown
	}
	key := procPinCacheKey(pin.Tool, ident)
	m.procPins.mu.Lock()
	if e, ok := m.procPins.entries[key]; ok {
		if e.eternal {
			st := e.status
			m.procPins.mu.Unlock()
			return st
		}
		if time.Since(e.at) < pinProbeRetryInterval {
			m.procPins.mu.Unlock()
			return adapter.PinUnknown
		}
	}
	m.procPins.mu.Unlock()
	if !ensure {
		return adapter.PinUnknown
	}

	m.targetPins.mu.Lock()
	if m.targetPins.localBusy[key] {
		m.targetPins.mu.Unlock()
		return adapter.PinUnknown
	}
	release, ok := m.acquireTargetPinSlot()
	if !ok {
		m.targetPins.mu.Unlock()
		return adapter.PinUnknown
	}
	m.targetPins.localBusy[key] = true
	m.targetPins.mu.Unlock()

	go func() {
		defer release()
		version, outcome := m.executeProcPinProbe(procExe, ident, pid, pin)
		st := adapter.PinUnknown
		if outcome == procPinMeasured {
			st = adapter.PinStatus(pin.Constraint, version)
		}
		if outcome != procPinInvalid {
			// Same cache discipline as the synchronous composer path: an
			// invalid measurement learned nothing about the inode, and
			// caching a negative would suppress sibling sessions' probes
			// against the same binary for the retry window.
			m.procPins.mu.Lock()
			m.procPins.entries[key] = procPinEntry{status: st, version: version, eternal: outcome == procPinMeasured, at: time.Now()}
			m.procPins.mu.Unlock()
		}
		m.targetPins.mu.Lock()
		delete(m.targetPins.localBusy, key)
		m.targetPins.mu.Unlock()
		if done != nil {
			done()
		}
	}()
	return adapter.PinUnknown
}

// curatedPinForProcess resolves the adapter pin a foreground process can
// bind, using the same pure process-match contract detection uses. The
// scrape uses it to collect pin evidence only where machine input can
// exist — ordinary shells and readers never pay pin-probe round trips.
func curatedPinForProcess(info proc.Info) *adapter.AdapterPin {
	for _, ad := range adapter.All() {
		if ad.MatchesProcess(info.Name(), info.Argv) {
			pin := ad.Pin()
			return &pin
		}
	}
	return nil
}

func sshPinProcessKey(profileID int64, tool string, fg proc.Info) string {
	// pid/pgid alone are not process-image identity: a foreground shell or
	// supervised CLI can exec in place and keep both. The scrape-visible
	// argv shape is part of the key so that evidence collected for one
	// foreground image can never be applied to the next image merely
	// because the numeric process identity survived exec.
	argv := strings.Join(fg.Argv, "\x00")
	return fmt.Sprintf("%d\x00%s\x00%d\x00%d\x00%s\x00%s", profileID, tool, fg.PID, fg.PGID, fg.Name(), argv)
}

// dropSSHTargetPin discards process-scoped endpoint evidence when its
// owning binding moves on. Unlike local inode evidence — intentionally
// shared and eternal per immutable inode — an SSH entry keys to one live
// remote process identity; once that process stops owning the session's
// foreground it has no consumer, and retaining it would make daemon memory
// proportional to every agent ever run. An in-flight measurement is not
// resurrected: completion writes only if the same entry object is still
// registered.
func (m *Manager) dropSSHTargetPin(target domain.Target, tool string, fg proc.Info) {
	if target.Kind != "ssh" || tool == "" || fg.PID == 0 || m.targetPins == nil {
		return
	}
	profileID, err := strconv.ParseInt(target.ID, 10, 64)
	if err != nil {
		return
	}
	m.targetPins.mu.Lock()
	delete(m.targetPins.ssh, sshPinProcessKey(profileID, tool, fg))
	m.targetPins.mu.Unlock()
}

func (m *Manager) sshTargetPinStatus(profileID int64, pin adapter.AdapterPin, fg proc.Info, ensure bool, done func()) string {
	key := sshPinProcessKey(profileID, pin.Tool, fg)
	currentIdent, identOK := "", false
	if m.scrape != nil {
		currentIdent, identOK = m.scrape.pinIdentity(profileID, key)
	}
	m.targetPins.mu.Lock()
	e := m.targetPins.ssh[key]
	if e != nil {
		if e.busy {
			m.targetPins.mu.Unlock()
			return adapter.PinUnknown
		}
		// Positive and constraint-negative measurements are eternal per
		// endpoint inode exactly like local evidence — but validity is
		// anchored in the current scrape's freshly measured stat identity,
		// not in the passage of time. A same-argv exec-in-place or binary
		// replacement therefore invalidates the entry on the next process
		// scrape even though ps cannot see the inode transition.
		if e.measured && identOK && e.identity == currentIdent {
			st := e.status
			m.targetPins.mu.Unlock()
			return st
		}
		// Failed probes are not measurements; they retain the retry
		// cooldown so a persistently-unprobeable endpoint does not execute
		// stat+version chains on every scan.
		if !e.measured && time.Since(e.at) < pinProbeRetryInterval {
			m.targetPins.mu.Unlock()
			return adapter.PinUnknown
		}
	}
	if !ensure {
		m.targetPins.mu.Unlock()
		return adapter.PinUnknown
	}
	if !identOK {
		// No fresh endpoint inode evidence, no probe license. This also
		// avoids measuring a pid the scrape cannot currently attribute.
		m.targetPins.mu.Unlock()
		return adapter.PinUnknown
	}
	release, ok := m.acquireTargetPinSlot()
	if !ok {
		m.targetPins.mu.Unlock()
		return adapter.PinUnknown
	}
	if e == nil {
		e = &sshTargetPinProcess{}
		m.targetPins.ssh[key] = e
	}
	e.busy = true
	m.targetPins.mu.Unlock()

	go func() {
		defer release()
		status, version, identity, measured := m.measureSSHTargetPin(profileID, pin, fg.PID)
		m.targetPins.mu.Lock()
		if cur := m.targetPins.ssh[key]; cur == e {
			cur.status = status
			cur.version = version
			cur.identity = identity
			cur.measured = measured
			cur.at = time.Now()
			cur.busy = false
		}
		m.targetPins.mu.Unlock()
		if done != nil {
			done()
		}
	}()
	return adapter.PinUnknown
}

func (m *Manager) pinProbeOutputCap() int {
	if m.cfg.PinProbeOutputMaxKB <= 0 {
		return 64 * 1024
	}
	return m.cfg.PinProbeOutputMaxKB * 1024
}

// measureSSHTargetPin executes the endpoint-side target-correct pin
// measurement. The stat probes are part of the measurement, not metadata:
// the version execution is valid only when the executable inode identity
// is identical before and after it. All three commands are structured
// argv and independently broker-audited.
func (m *Manager) measureSSHTargetPin(profileID int64, pin adapter.AdapterPin, pid int) (status, version, identity string, measured bool) {
	if m.sshConn == nil || m.br == nil || m.scrape == nil || pid == 0 {
		return "", "", "", false
	}
	probeTimeout := time.Duration(m.cfg.SSHInsertProbeTimeoutMS) * time.Millisecond
	if probeTimeout <= 0 {
		probeTimeout = 3 * time.Second
	}
	outputCap := m.pinProbeOutputCap()
	connectTimeout := time.Duration(m.cfg.SSHConnectTimeoutSec) * time.Second
	if connectTimeout <= 0 {
		connectTimeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout+5*probeTimeout)
	defer cancel()

	row, err := m.q.GetSSHProfile(ctx, profileID)
	if err != nil {
		return "", "", "", false
	}
	cp := scrapeConnProfile(row)
	conn, err := m.sshConn.Connect(ctx, cp)
	if err != nil {
		return "", "", "", false
	}
	if !m.scrape.revalidateEndpoint(ctx, cp, profileID) {
		return "", "", "", false
	}

	return m.measureSSHPinOnConn(ctx, conn, profileID, "adapter.pin_probe", pin, pid, probeTimeout, outputCap)
}

// measureSSHPinOnConn is the endpoint measurement proper. The stat probes
// are part of the measurement, not metadata: the version execution is
// valid only when the executable inode identity is identical before and
// after it. A single pre-check cannot close the pid-reuse window because
// /proc/<pid>/exe is re-resolved when the version child executes. All
// three commands are structured argv and independently broker-audited
// under the caller's evidence action.
func (m *Manager) measureSSHPinOnConn(ctx context.Context, conn execCapturer, profileID int64, action string, pin adapter.AdapterPin, pid int, timeout time.Duration, outputCap int) (status, version, identity string, measured bool) {
	procExe := "/proc/" + strconv.Itoa(pid) + "/exe"
	statArgv := []string{"stat", "-Lc", "%d:%i:%s:%y", procExe}
	beforeOut, err := m.probeSSHAction(ctx, conn, profileID, action, statArgv, timeout, outputCap)
	if err != nil {
		return "", "", "", false
	}
	before := strings.TrimSpace(string(beforeOut))
	if before == "" || strings.Contains(before, "\n") {
		return "", "", "", false
	}

	versionArgv := []string{procExe, "--version"}
	versionOut, err := m.probeSSHAction(ctx, conn, profileID, action, versionArgv, timeout, outputCap)
	if err != nil {
		return "", "", "", false
	}
	afterOut, err := m.probeSSHAction(ctx, conn, profileID, action, statArgv, timeout, outputCap)
	if err != nil {
		return "", "", "", false
	}
	after := strings.TrimSpace(string(afterOut))
	if after == "" || after != before {
		return "", "", "", false
	}
	version = adapter.ExtractVersion(string(versionOut), pin.VersionPattern)
	if version == "" {
		return "", "", "", false
	}
	status = adapter.PinStatus(pin.Constraint, version)
	return status, version, before, true
}

// probeSSHAction is the generalized brokered SSH evidence probe. Every
// daemon-originated remote execution is independently audited with its
// exact structured argv; output is bounded by the caller's evidence
// shape rather than one size fits all.
func (m *Manager) probeSSHAction(ctx context.Context, conn execCapturer, profileID int64, action string, argv []string, timeout time.Duration, maxBytes int) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	op := broker.Op{
		Actor:  auth.SystemPrincipal,
		Action: action,
		Target: "ssh:" + strconv.FormatInt(profileID, 10),
		Argv:   append([]string(nil), argv...),
		Risk:   broker.RiskInformational,
	}
	var out []byte
	err := m.br.Execute(probeCtx, op, func() error {
		var cerr error
		out, cerr = conn.ExecCapture(probeCtx, argv, maxBytes)
		return cerr
	})
	return out, err
}

// probeSSHPartialAction is probeSSHAction over the partial-tolerant
// capture primitive: multi-operand probes whose per-operand failures are
// expressed in output absence must not discard every successful operand's
// line because one operand exited the process table mid-probe. The
// audited operation is the identity capture, not stat's exit algebra: a
// scrape where one agent process exited mid-cycle is routine operation,
// not a probe failure — an "error" outcome row per ordinary process exit
// would cry wolf over the exact event the probe exists to track. The
// row's outcome is therefore the capture's truth — output faithfully
// collected is "ok" — while the exact structured argv remains the row's
// evidence and per-operand absence stays visible in the output shape.
func (m *Manager) probeSSHPartialAction(ctx context.Context, conn execCapturer, profileID int64, action string, argv []string, timeout time.Duration, maxBytes int) ([]byte, error) {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	op := broker.Op{
		Actor:  auth.SystemPrincipal,
		Action: action,
		Target: "ssh:" + strconv.FormatInt(profileID, 10),
		Argv:   append([]string(nil), argv...),
		Risk:   broker.RiskInformational,
	}
	var out []byte
	err := m.br.Execute(probeCtx, op, func() error {
		var cerr error
		out, cerr = conn.ExecCapturePartial(probeCtx, argv, maxBytes)
		// Operand-level failure is not a probe failure for a self-
		// attributing batch: absence already carries the per-operand
		// negative, so a nonzero remote exit with captured stdout leaves
		// the audited operation honest-success — the executed command ran
		// and its output was captured faithfully. The tolerance extends
		// exactly to exit-status failures and no further: a transport
		// failure, a timeout, or a cancelled probe is a real probe failure
		// and must audit as one, whatever partial output preceded it.
		var exitErr *ssh.ExitError
		if cerr != nil && len(out) > 0 && errors.As(cerr, &exitErr) {
			return nil
		}
		return cerr
	})
	return out, err
}
