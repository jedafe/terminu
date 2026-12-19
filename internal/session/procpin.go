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

	version, measured := m.executeProcPinProbe(procExe, ident, pid, pin)
	st := adapter.PinUnknown
	eternal := false
	if measured {
		st = adapter.PinStatus(pin.Constraint, version)
		eternal = true // constraint-evaluated truth is eternal per inode
	}
	m.procPins.mu.Lock()
	m.procPins.entries[key] = procPinEntry{status: st, version: version, eternal: eternal, at: time.Now()}
	m.procPins.mu.Unlock()
	return st == adapter.PinVerified
}

// executeProcPinProbe runs the brokered version measurement against the
// process inode. The measurement is guarded against the pid-reuse race:
// the inode identity is re-resolved after execution and the result is
// discarded unless it is exactly the identity the evidence keys to — a
// mismatched probe is no measurement, never a measurement of the wrong
// binary. measured=false means no constraint evaluation happened at all.
func (m *Manager) executeProcPinProbe(procExe, ident string, pid int, pin adapter.AdapterPin) (version string, measured bool) {
	argv := []string{procExe, "--version"}
	run := func() (string, error) {
		ver := probeVersionArgvPattern(argv, pin.VersionPattern, m.cfg.PinProbeOutputMaxKB*1024)
		// the re-verification is part of the measurement, inside the same
		// audited operation: execution occupied a window in which the
		// process may have exited and its pid been recycled
		if _, identAfter, ok := proc.ExeIdentity(pid); !ok || identAfter != ident {
			return "", errPinNoVersion
		}
		if ver == "" {
			return "", errPinNoVersion
		}
		return ver, nil
	}
	if m.br == nil {
		// unbrokered test rigs execute the mechanics directly — the
		// production path never reaches here because SetBroker is wired
		// before serving
		ver, err := run()
		if err != nil {
			return "", false
		}
		return ver, true
	}
	op := broker.Op{
		Actor: auth.SystemPrincipal, Action: "adapter.pin_probe", Target: "local",
		Argv: argv, Risk: broker.RiskInformational,
	}
	ver := ""
	measuredErr := error(nil)
	err := m.br.Execute(context.Background(), op, func() error {
		var rerr error
		ver, rerr = run()
		measuredErr = rerr
		return rerr
	})
	if broker.IsAuditError(err) {
		slog.Warn("proc pin probe audit write failed", "tool", pin.Tool, "err", err)
		return "", false
	}
	if measuredErr != nil || ver == "" {
		return "", false
	}
	return ver, true
}
