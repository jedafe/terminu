// Ref: .teos/adr/ADR-015-insert-no-enter.md amendment A2 — the composer
// evidence chain's pin link, target-correct form. The badge-oriented pin
// store measures the installed binary per tool; the insertion gate needs
// stronger truth — the version of the binary the foreground process is
// actually running, measured invocation-time through the kernel inode.
// Evidence is keyed by inode identity (device, inode, size, mtime) so it
// never outlives the binary it measured: an in-place upgrade keys
// differently and re-probes honestly, a deleted-but-running binary
// measures correctly through /proc/<pid>/exe, and a recycled inode
// number cannot accidentally collide. Constraint-evaluated truth is
// eternal per inode; probe failures expire on the retry interval.
package session

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/proc"
)

// procPinEntry is one inode's measured truth. verified and
// constraint-unverified outcomes are eternal — the same inode is the
// same measurement forever. failure entries expire after
// pinProbeRetryInterval so a transiently-unprobeable binary does not
// stay unknown forever, while a persistently-failing one costs at most
// one bounded probe per interval rather than one per invocation.
type procPinEntry struct {
	status  string // adapter pin vocabulary: verified | unverified
	version string
	eternal bool // constraint-evaluated — never re-probe this inode
	at      time.Time
}

// procPinStore is the invocation-time per-process pin evidence cache —
// in-memory only, daemon-lifetime. Restart invalidates by construction,
// exactly as the node machinery's evidence does.
type procPinStore struct {
	mu      sync.Mutex
	entries map[string]procPinEntry // key: tool + "\x00" + inode identity
}

func newProcPinStore() *procPinStore {
	return &procPinStore{entries: map[string]procPinEntry{}}
}

// verifyProcessPin answers whether the exact binary running as pid
// satisfies the adapter's pin constraint — measuring the process's own
// kernel inode invocation-time, never a PATH-resolved stand-in. Any
// failure shape answers false: the evidence is positive or absent.
func (m *Manager) verifyProcessPin(pin adapter.AdapterPin, pid int) bool {
	procExe, ident, ok := proc.ExeIdentity(pid)
	if !ok {
		return false
	}
	key := pin.Tool + "\x00" + ident

	m.procPins.mu.Lock()
	if e, ok := m.procPins.entries[key]; ok {
		if e.eternal {
			st := e.status
			m.procPins.mu.Unlock()
			return st == adapter.PinVerified
		}
		if time.Since(e.at) < pinProbeRetryInterval {
			m.procPins.mu.Unlock()
			return false // inside the failure retry window
		}
	}
	m.procPins.mu.Unlock()

	// Composer evidence is invocation-time and synchronous, but it is the
	// same target-correct probe work as prompt-actuation evidence — the
	// catalogued cardinality bound must cover both shapes, not only the
	// asynchronous prompt-pin path.
	release, ok := m.acquireTargetPinSlot()
	if !ok {
		return false
	}
	defer release()

	version, outcome := m.executeProcPinProbe(procExe, ident, pid, pin)
	st := adapter.PinUnknown
	if outcome == procPinMeasured {
		st = adapter.PinStatus(pin.Constraint, version)
	}
	if outcome != procPinInvalid {
		// Measured truth is eternal per inode; executed-but-unversionable
		// is an inode-level fact cached for the retry window. Only a
		// measurement that never happened — the process died or its pid
		// was recycled under the probe — caches nothing: nothing was
		// learned about the inode, and a negative entry would poison the
		// shared inode cache against every other session running the same
		// binary for the whole retry window.
		m.procPins.mu.Lock()
		m.procPins.entries[key] = procPinEntry{status: st, version: version, eternal: outcome == procPinMeasured, at: time.Now()}
		m.procPins.mu.Unlock()
	}
	return st == adapter.PinVerified
}

// procPinOutcome is the three-valued result of one pin measurement
// attempt. The distinction that matters for caching: invalid means the
// measurement never happened (process instability — nothing was learned
// about the inode), while unprobeable means execution completed against
// identity-verified binary truth but yielded no version (an inode-level
// fact other sessions running the same binary share).
type procPinOutcome int

const (
	procPinInvalid     procPinOutcome = iota // no measurement — process died or pid recycled under the probe
	procPinUnprobeable                       // measured the right inode, but it yields no version truth
	procPinMeasured                          // constraint-evaluated — eternal per inode
)

// executeProcPinProbe runs the brokered version measurement against the
// process inode. The measurement is guarded against the pid-reuse race:
// the inode identity is re-resolved after execution and the result is
// discarded unless it is exactly the identity the evidence keys to — a
// mismatched probe is no measurement, never a measurement of the wrong
// binary. Only procPinMeasured means a constraint evaluation happened.
func (m *Manager) executeProcPinProbe(procExe, ident string, pid int, pin adapter.AdapterPin) (version string, outcome procPinOutcome) {
	argv := []string{procExe, "--version"}
	// run separates the two negative shapes exactly: identity instability
	// means nothing was learned (invalid), while a completed execution
	// against the intact identity without version output is a fact about
	// this inode (unprobeable).
	run := func() (string, procPinOutcome) {
		ver := probeVersionArgvPattern(argv, pin.VersionPattern, m.cfg.PinProbeOutputMaxKB*1024)
		// the re-verification is part of the measurement, inside the same
		// audited operation: execution occupied a window in which the
		// process may have exited and its pid been recycled
		if _, identAfter, ok := proc.ExeIdentity(pid); !ok || identAfter != ident {
			return "", procPinInvalid
		}
		if ver == "" {
			return "", procPinUnprobeable
		}
		return ver, procPinMeasured
	}
	if m.br == nil {
		// unbrokered test rigs execute the mechanics directly — the
		// production path never reaches here because SetBroker is wired
		// before serving
		return run()
	}
	op := broker.Op{
		Actor: auth.SystemPrincipal, Action: "adapter.pin_probe", Target: "local",
		Argv: argv, Risk: broker.RiskInformational,
	}
	ver := ""
	outcome = procPinInvalid
	err := m.br.Execute(context.Background(), op, func() error {
		var o procPinOutcome
		ver, o = run()
		outcome = o
		if o != procPinMeasured {
			return errPinNoVersion
		}
		return nil
	})
	if broker.IsAuditError(err) {
		slog.Warn("proc pin probe audit write failed", "tool", pin.Tool, "err", err)
		return "", procPinInvalid
	}
	return ver, outcome
}
