// Ref: .teos/sections/06 — adapter pin records. Declared pins sync at
// boot from the compiled adapters; the version probe runs lazily on
// first bind per tool as a bounded, brokered child process and persists
// seen_version + status.
package session

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/adapter"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/hostctx"
	cmdregistry "github.com/jedafe/terminu/internal/registry"
)

// pinProbeTimeout bounds one --version scrape. Failed probes may retry
// after pinProbeRetryInterval so a tool installed or fixed after the first
// bind does not stay unknown until daemon restart; successful probes are
// refreshed on the same interval so upgrades do not go stale for a
// long-lived daemon.
const (
	pinProbeTimeout       = 3 * time.Second
	pinProbeRetryInterval = 5 * time.Minute
)

// pinStore tracks per-tool pin status: the declared constraint synced
// from Pin(), plus the last probed binary version. status map is the
// read path (agent.state /api surfaces); the table is its persistence.
type pinStore struct {
	q *gen.Queries

	mu            sync.Mutex
	status        map[string]string    // tool -> verified|unverified|unknown
	probed        map[string]bool      // tool -> version successfully observed this run
	probeBusy     map[string]bool      // tool -> probe goroutine in flight
	probeFailedAt map[string]time.Time // tool -> last failed/empty attempt
	seen          map[string]string    // tool -> last seen_version
	cstr          map[string]string    // tool -> declared constraint
	execute       func(tool string) string
}

func newPinStore(q *gen.Queries) *pinStore {
	return &pinStore{q: q, status: map[string]string{},
		probed: map[string]bool{}, probeBusy: map[string]bool{},
		probeFailedAt: map[string]time.Time{}, seen: map[string]string{}, cstr: map[string]string{}}
}

// SyncDeclared upserts every compiled adapter's pin (tool, constraint,
// verified_at) at boot and warms the status map from the last seen
// version recorded in a previous run.
func (p *pinStore) SyncDeclared(ctx context.Context, adapters []adapter.Adapter) error {
	for _, a := range adapters {
		pin := a.Pin()
		if err := p.q.UpsertAdapterPin(ctx, gen.UpsertAdapterPinParams{
			Tool: pin.Tool, PinConstraint: pin.Constraint, VerifiedAt: pin.VerifiedAt,
		}); err != nil {
			return err
		}
		p.mu.Lock()
		p.cstr[pin.Tool] = pin.Constraint
		p.mu.Unlock()
	}
	rows, err := p.q.ListAdapterPins(ctx)
	if err != nil {
		return err
	}
	p.mu.Lock()
	for _, row := range rows {
		p.seen[row.Tool] = row.SeenVersion
		if c := p.cstr[row.Tool]; c != "" && row.PinConstraint != c {
			p.status[row.Tool] = adapter.PinStatus(c, row.SeenVersion)
		} else if row.Status != "" {
			// A failed current probe must not become verified again merely
			// because an older seen_version still satisfies the constraint.
			p.status[row.Tool] = row.Status
		} else if c := p.cstr[row.Tool]; c != "" {
			p.status[row.Tool] = adapter.PinStatus(c, row.SeenVersion)
		}
	}
	p.mu.Unlock()
	return nil
}

// Status reports the pin badge for a tool — unknown until a version is
// observed for its constraint.
func (p *pinStore) Status(tool string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.status[tool]; ok {
		return s
	}
	return adapter.PinUnknown
}

// Seen reports the last probed binary version ("" when never probed).
func (p *pinStore) Seen(tool string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen[tool]
}

// setExecute wires the probe closure under the store lock. Production
// installs it before serving, but the locked contract keeps tests and any
// future runtime rewire race-free.
func (p *pinStore) setExecute(fn func(string) string) {
	p.mu.Lock()
	p.execute = fn
	p.mu.Unlock()
}

// Probe kicks the bounded version check for a bound tool — async by
// contract so the detection loop never stalls on exec. A successful
// version observation is refreshed after the probe interval; a failed/missing probe becomes
// eligible again after pinProbeRetryInterval instead of sticking forever.
func (p *pinStore) Probe(tool string, done func(string)) {
	p.mu.Lock()
	if p.probeBusy[tool] || time.Since(p.probeFailedAt[tool]) < pinProbeRetryInterval {
		st := p.status[tool]
		p.mu.Unlock()
		done(st)
		return
	}
	p.probeBusy[tool] = true
	p.probeFailedAt[tool] = time.Now() // reserve the retry window before exec
	execute := p.execute
	cstr := p.cstr[tool]
	p.mu.Unlock()
	go func() {
		ver := ""
		if execute != nil {
			ver = execute(tool)
		}
		st := adapter.PinUnknown
		if ver != "" {
			st = adapter.PinStatus(cstr, ver)
		}
		p.mu.Lock()
		seen := ver
		if seen == "" {
			seen = p.seen[tool] // a failed scrape must not erase the last real observation
		}
		p.mu.Unlock()
		if err := p.q.UpdatePinSeen(context.Background(), gen.UpdatePinSeenParams{
			SeenVersion: seen, Status: st, Tool: tool,
		}); err != nil {
			slog.Warn("adapter pin persistence failed", "tool", tool, "err", err)
		}
		p.mu.Lock()
		delete(p.probeBusy, tool)
		if ver != "" {
			p.probed[tool] = true
		}
		p.seen[tool] = seen
		p.status[tool] = st
		p.mu.Unlock()
		done(st)
	}()
}

// resolvePinProbeExe applies host placement to pin-probe lookup: agents
// install per-user, not necessarily on the daemon account's PATH.
func resolvePinProbeExe(pl hostctx.Placement, tool string) string {
	if pl.Nsenter {
		return "" // direct container execution cannot prove the host tool version
	}
	return hostctx.LookupExeFor(pl, tool, cmdregistry.UserBinDirs())
}

// probeVersionExe runs one already-resolved version-probe argv with a
// hard timeout and extracts a semver-ish token. Env is scrubbed like the
// session spawn path — TU_* never reaches a child.
func probeVersionExe(exe, arg string) string {
	return probeVersionArgv([]string{exe, arg})
}

func probeVersionArgv(argv []string) string {
	return probeVersionArgvPattern(argv, "", 64*1024)
}

// probeChildEnv is the strict probe-child environment. argv[0] is always
// already resolved/absolute in production, so PATH is deliberately absent:
// version probes must not inherit daemon service secrets or accidentally
// resolve helper programs through a daemon-specific search path. HOME,
// USER, and LANG survive because some CLIs require basic user locale/home
// truth to print their version at all — the same boundary the node-side
// licensed probe uses.
func probeChildEnv() []string {
	env := make([]string, 0, 3)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "HOME=") || strings.HasPrefix(e, "USER=") || strings.HasPrefix(e, "LANG=") {
			env = append(env, e)
		}
	}
	return env
}

// probeVersionArgvPattern is probeVersionArgv with adapter-declared
// extraction — the pattern is authoritative when present, noise-rejecting
// exactly as the node and SSH measurements are. Output is byte-capped:
// a broken or hostile --version implementation is a failed probe, never
// an unbounded memory consumer in the daemon.
func probeVersionArgvPattern(argv []string, pattern string, maxBytes int) string {
	if len(argv) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	ctx, cancel := context.WithTimeout(context.Background(), pinProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = probeChildEnv()
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw // several CLIs print versions on stderr
	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return ""
	}
	go func() {
		_ = cmd.Wait()
		_ = pw.Close()
	}()
	out, _ := io.ReadAll(io.LimitReader(pr, int64(maxBytes)+1))
	cancel() // a cap overflow or a completed read both end the measurement window
	_ = pr.Close()
	if len(out) > maxBytes {
		return ""
	}
	return adapter.ExtractVersion(string(out), pattern)
}

// probeVersionArg resolves and runs one exact version-probe argv. The
// brokered production path resolves once up front so the audit row names
// the executable that actually ran.
func probeVersionArg(pl hostctx.Placement, tool, arg string) string {
	exe := resolvePinProbeExe(pl, tool)
	if exe == "" {
		return ""
	}
	return probeVersionExe(exe, arg)
}

// probeVersion is the unbrokered mechanics helper used by probe unit
// tests: --version, then the legacy `version` fallback. Production reaches
// these mechanics only through pinStore.execute, wired to broker.Execute.
func probeVersion(tool string) string {
	for _, arg := range []string{"--version", "version"} {
		if ver := probeVersionArg(hostctx.Placement{}, tool, arg); ver != "" {
			return ver
		}
	}
	return ""
}
