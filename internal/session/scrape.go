// Ref: .teos/sections/08-infrastructure-view.md — remote detection.
// The bounded remote ps scrape: one scrape per interval per profile
// (never per session), only while the profile has live sessions — an
// idle profile is never scraped. The probe is brokered daemon-originated
// execution like --help discovery: SystemPrincipal rows, structured
// argv, audit pair per scrape.
//
// Everything downstream of the scrape is conservative-by-contract:
// correlation binds only unambiguous channel roots and every failure —
// transport, parse, ambiguity, staleness — degrades the session to
// screen-only detection rather than guessing a process binding.
package session

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/proc"
)

// psScrapeMaxBytes bounds one scrape's capture — generous headroom over
// real tables (a 500-process host is ~75 KiB) while keeping a hostile or
// broken remote command from turning a bounded probe into a memory
// problem. Overflow is an error, never a truncated lie.
const psScrapeMaxBytes = 1 << 20

// scrapeStaleAfter multiples: a binding older than three intervals has
// missed two full scrapes — beyond that the process table has surely
// moved on and reporting it would be a stale lie dressed as detection.
const scrapeStaleIntervals = 3

// profileScrape is one profile's scrape state: the live channels to
// correlate, the cached correlation, and the loop handle.
type profileScrape struct {
	channels map[string][]string // session id → spawn argv
	cancel   context.CancelFunc

	mu             sync.RWMutex
	bound          map[string]proc.Info
	pinIdent       map[string]string // sshPinProcessKey → endpoint executable identity
	pinIdentOwners map[string]string // sshPinProcessKey → owning session id
	scrapedAt      time.Time
}

// scraper owns all profiles' scrape loops. Lifecycle follows the live
// session population exactly: first live session starts the loop, last
// one dying stops it.
type scraper struct {
	mgr *Manager

	mu       sync.Mutex
	profiles map[int64]*profileScrape
}

func newScraper(m *Manager) *scraper {
	return &scraper{mgr: m, profiles: map[int64]*profileScrape{}}
}

// track registers one live ssh channel. First registration starts the
// profile's loop; the first scrape runs immediately so detection isn't
// blind for a full interval after spawn.
func (s *scraper) track(profileID int64, sessionID string, argv []string) {
	s.mu.Lock()
	ps, ok := s.profiles[profileID]
	if !ok {
		ps = &profileScrape{channels: map[string][]string{}}
		s.profiles[profileID] = ps
		// Register before the loop starts: the first scrape fires
		// immediately to beat spawn blindness, and an unregistered
		// first tick would waste that design point entirely.
		ps.channels[sessionID] = append([]string(nil), argv...)
		ctx, cancel := context.WithCancel(context.Background())
		ps.cancel = cancel
		go s.loop(ctx, profileID, ps)
	} else {
		ps.channels[sessionID] = append([]string(nil), argv...)
	}
	s.mu.Unlock()
}

// untrack drops a dead session's channel; the loop stops when the
// profile goes idle — the never-scrape-an-idle-profile contract.
func (s *scraper) untrack(profileID int64, sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, ok := s.profiles[profileID]
	if !ok {
		return
	}
	delete(ps.channels, sessionID)
	if len(ps.channels) == 0 {
		ps.cancel()
		delete(s.profiles, profileID)
	}
}

// foreground answers the session's binder query from the latest
// snapshot — never blocking on the transport. Absent, ambiguous, or
// stale bindings all report the same honest error: detection degrades
// to screen-only, which is the spec's designed fallback, not a failure.
func (s *scraper) foreground(profileID int64, sessionID string) (proc.Info, error) {
	s.mu.Lock()
	ps, ok := s.profiles[profileID]
	s.mu.Unlock()
	if !ok {
		return proc.Info{}, proc.ErrNoProcess
	}
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if time.Since(ps.scrapedAt) > scrapeStaleIntervals*s.interval() {
		return proc.Info{}, proc.ErrNoProcess
	}
	info, ok := ps.bound[sessionID]
	if !ok {
		return proc.Info{}, proc.ErrNoProcess
	}
	return info, nil
}

// pinIdentity returns the current scrape's endpoint executable identity
// for one target-pin process key. It obeys exactly the same staleness
// boundary as foreground bindings: old identity is worse than none.
func (s *scraper) pinIdentity(profileID int64, key string) (string, bool) {
	s.mu.Lock()
	ps, ok := s.profiles[profileID]
	s.mu.Unlock()
	if !ok {
		return "", false
	}
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if time.Since(ps.scrapedAt) > scrapeStaleIntervals*s.interval() {
		return "", false
	}
	ident, ok := ps.pinIdent[key]
	return ident, ok
}

func (s *scraper) interval() time.Duration {
	sec := s.mgr.cfg.SSHPSIntervalSec
	if sec < 1 {
		sec = 5 // the catalog floor — config validation normally guarantees it
	}
	return time.Duration(sec) * time.Second
}

// loop is one profile's scrape cadence. First tick immediate: spawn
// blindness is a worse cost than one early probe.
func (s *scraper) loop(ctx context.Context, profileID int64, ps *profileScrape) {
	s.scrape(ctx, profileID, ps)
	ticker := time.NewTicker(s.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.scrape(ctx, profileID, ps)
		}
	}
}

// scrape runs one probe cycle: brokered capture → parse → correlate →
// publish. Any failure leaves the previous snapshot in place — the
// staleness window, not the failure counter, decides when bindings
// stop being reportable.
func (s *scraper) scrape(ctx context.Context, profileID int64, ps *profileScrape) {
	if s.mgr.sshConn == nil || s.mgr.br == nil {
		return
	}
	row, err := s.mgr.q.GetSSHProfile(ctx, profileID)
	if err != nil {
		return // profile deleted under a live scrape — the loop dies with the sessions
	}
	cp := scrapeConnProfile(row)
	conn, err := s.mgr.sshConn.Connect(ctx, cp)
	if err != nil {
		return // transport down — sessions are dying honestly anyway
	}
	// Like spawn, the scrape must not cross a mutation/deletion boundary
	// on the pre-mutation machine. The probe is daemon-originated, but it
	// is still bytes executed at the endpoint and obeys the same race rule.
	if !s.revalidateEndpoint(ctx, cp, profileID) {
		return
	}
	// Snapshot the channel set once per cycle: the table and the
	// descriptors must be contemporary with each other or correlation
	// compares different moments in time.
	s.mu.Lock()
	descs := make([]proc.ChannelDescriptor, 0, len(ps.channels))
	for sid, argv := range ps.channels {
		descs = append(descs, proc.ChannelDescriptor{SessionID: sid, Argv: argv})
	}
	s.mu.Unlock()
	if len(descs) == 0 {
		return
	}

	// The probe is bounded by the interval itself: a scrape that cannot
	// complete within its own cadence is worse than useless — it would
	// queue behind itself.
	probeCtx, cancel := context.WithTimeout(ctx, s.interval())
	defer cancel()
	op := broker.Op{
		Actor:  auth.SystemPrincipal,
		Action: "ssh.ps_scrape",
		Target: "ssh:" + strconv.FormatInt(profileID, 10),
		Argv:   proc.PSArgv,
		Risk:   broker.RiskInformational,
	}
	var out []byte
	err = s.mgr.br.Execute(probeCtx, op, func() error {
		var cerr error
		out, cerr = conn.ExecCapture(probeCtx, proc.PSArgv, psScrapeMaxBytes)
		return cerr
	})
	if err != nil {
		return // audited failure — the previous snapshot ages honestly
	}
	bound := proc.Correlate(proc.ParsePS(string(out)), descs)
	pinIdent, pinOwners := s.scrapePinIdentities(probeCtx, conn, profileID, bound)
	ps.mu.Lock()
	changed := scrapeBindingEdges(ps.bound, bound)
	changed = appendUniqueStrings(changed, scrapePinIdentityEdges(ps.pinIdent, pinIdent, ps.pinIdentOwners, pinOwners)...)
	ps.bound = bound
	ps.pinIdent = pinIdent
	ps.pinIdentOwners = pinOwners
	ps.scrapedAt = time.Now()
	ps.mu.Unlock()
	// A scrape edge is detection evidence, not background bookkeeping: the
	// output gate often fired while the previous scrape still showed the
	// shell, and a waiting agent produces no further output by definition.
	// Wake only sessions whose binding actually changed; quiet sessions
	// still do no per-tick process work.
	s.mgr.processEvidenceEdges(changed)
}

func scrapeBindingEdges(old, next map[string]proc.Info) []string {
	seen := map[string]bool{}
	var changed []string
	for sid, ni := range next {
		seen[sid] = true
		oi, ok := old[sid]
		if !ok || !oi.Same(ni) || oi.Name() != ni.Name() || !slices.Equal(oi.Argv, ni.Argv) {
			changed = append(changed, sid)
		}
	}
	for sid := range old {
		if !seen[sid] {
			changed = append(changed, sid)
		}
	}
	return changed
}

// scrapePinIdentities refreshes executable-inode identity only for
// foreground processes a curated adapter can bind. Shells and ordinary
// readers do not need pin evidence, so the added endpoint work is bounded
// by live agent sessions rather than by every remote process.
//
// The probes are one batched stat invocation per scrape — never one round
// trip per session. Per-session sequential probing multiplied the endpoint
// RTT by the agent count: on high-latency endpoints the cycle could not
// complete inside its own interval, chronically starving pin identity and
// flapping actuation availability. One structured-argv stat carries every
// operand in a single round trip; per-operand failure (a process exiting
// mid-scrape) is expressed by absence in the output, exactly the granular
// failure shape sequential probing had. Missing/failed identity remains
// deliberate: prompt actuation fails closed.
func (s *scraper) scrapePinIdentities(ctx context.Context, conn execCapturer, profileID int64, bound map[string]proc.Info) (map[string]string, map[string]string) {
	idents, owners := map[string]string{}, map[string]string{}
	if len(bound) == 0 {
		return idents, owners
	}
	timeout := time.Duration(s.mgr.cfg.SSHInsertProbeTimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	// pid → owning (key, session) pairs. Distinct sessions foregrounding
	// the same process share one operand; distinct processes never share
	// a pid, so the operand list is the deduplicated pid set.
	type pinTarget struct {
		key       string
		sessionID string
	}
	byPID := map[int][]pinTarget{}
	pids := []int{}
	for sessionID, info := range bound {
		pin := curatedPinForProcess(info)
		if pin == nil {
			continue
		}
		if _, ok := byPID[info.PID]; !ok {
			pids = append(pids, info.PID)
		}
		byPID[info.PID] = append(byPID[info.PID], pinTarget{
			key:       sshPinProcessKey(profileID, pin.Tool, info),
			sessionID: sessionID,
		})
	}
	if len(pids) == 0 {
		return idents, owners
	}
	slices.Sort(pids)
	// The format prefixes each line with the operand path so output lines
	// self-attribute regardless of which operands failed — stat reports
	// missing operands on stderr (uncaptured) and continues. The identity
	// fields after the prefix are byte-exactly the invocation-measurement
	// format (%d:%i:%s:%y on the same path), so scrape anchors and
	// measurement anchors compare as plain strings.
	argv := []string{"stat", "-Lc", "%n %d:%i:%s:%y"}
	for _, pid := range pids {
		argv = append(argv, "/proc/"+strconv.Itoa(pid)+"/exe")
	}
	// The capture cap scales with operand count: each line is bounded by
	// the fixed format (path + numeric tuple + human mtime), far inside
	// 128 bytes.
	capBytes := len(pids) * 128
	if floor := s.mgr.pinProbeOutputCap(); capBytes < floor {
		capBytes = floor
	}
	// The capture's truth is output-shaped: hard failure and empty success
	// are the same honest negative — no endpoint identity this cycle, and
	// actuation fails closed until a scrape collects one.
	buf, _ := s.mgr.probeSSHPartialAction(ctx, conn, profileID, "ssh.pin_identity_scrape", argv, timeout, capBytes)
	if len(buf) == 0 {
		return idents, owners
	}
	for pid, ident := range parseBatchedStatIdents(string(buf)) {
		for _, tgt := range byPID[pid] {
			idents[tgt.key] = ident
			owners[tgt.key] = tgt.sessionID
		}
	}
	return idents, owners
}

// parseBatchedStatIdents decodes the batched pin-identity capture. Every
// line must self-attribute as `/proc/<pid>/exe <identity>`; anything else
// — a truncated final line, stderr debris a foreign stat interleaves, a
// hostile endpoint's noise — is skipped rather than guessed. The identity
// itself is validated for exactly the tuple shape the invocation-time
// measurement produces so the two anchors never compare across formats.
func parseBatchedStatIdents(out string) map[int]string {
	idents := map[int]string{}
	for line := range strings.Lines(out) {
		// strings.Lines keeps the line terminator; the anchor comparison
		// is byte-exact against the invocation measurement, so neither a
		// trailing \n nor a CRLF endpoint's \r may survive into it.
		line = strings.TrimRight(line, "\r\n")
		rest, ok := strings.CutPrefix(line, "/proc/")
		if !ok {
			continue
		}
		pidStr, ident, ok := strings.Cut(rest, "/exe ")
		if !ok {
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			continue
		}
		if !validStatIdentityShape(ident) {
			continue
		}
		idents[pid] = ident
	}
	return idents
}

// validStatIdentityShape pins the `%d:%i:%s:%y` tuple: numeric device,
// inode, size fields, then the human mtime. The shape check is what makes
// cross-format comparison impossible — a foreign or truncated line can
// never validate as an anchor.
func validStatIdentityShape(ident string) bool {
	fields := strings.SplitN(ident, ":", 4)
	if len(fields) != 4 || fields[3] == "" {
		return false
	}
	for _, f := range fields[:3] {
		if f == "" {
			return false
		}
		for _, r := range f {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// scrapePinIdentityEdges translates executable-identity transitions back
// to their owning sessions. Identity changes matter even when pid and
// argv are unchanged: exec-in-place and some self-update shapes are
// invisible in ps but exactly what target-correct evidence must invalidate.
func scrapePinIdentityEdges(old, next, oldOwners, nextOwners map[string]string) []string {
	ids := map[string]bool{}
	var out []string
	add := func(key string) {
		owner := nextOwners[key]
		if owner == "" {
			owner = oldOwners[key]
		}
		if owner != "" && !ids[owner] {
			ids[owner] = true
			out = append(out, owner)
		}
	}
	for key, ni := range next {
		if old[key] != ni {
			add(key)
		}
	}
	for key := range old {
		if _, ok := next[key]; !ok {
			add(key)
		}
	}
	return out
}

func appendUniqueStrings(in []string, more ...string) []string {
	seen := map[string]bool{}
	for _, v := range in {
		seen[v] = true
	}
	for _, v := range more {
		if !seen[v] {
			seen[v] = true
			in = append(in, v)
		}
	}
	return in
}

// revalidateEndpoint enforces the mutation/deletion boundary between
// connect and probe: false means the scrape must not execute. The drop is
// deletion-or-mutation-only: any other read failure — above all the
// loop's own cancellation when the last session untracks — is not
// evidence about the endpoint, and dropping the multiplexed transport
// for it can kill sessions a concurrent re-track just spawned (SSH death
// is honest death; there is no resume to paper over a spurious drop).
// remote.go's spawn path already encodes exactly this split.
func (s *scraper) revalidateEndpoint(ctx context.Context, cp conn.Profile, profileID int64) bool {
	current, err := s.mgr.q.GetSSHProfile(ctx, profileID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			s.mgr.sshConn.Drop(cp.ID)
		}
		return false
	}
	if !cp.EndpointEquals(current.Host, int(current.Port), current.User) {
		s.mgr.sshConn.Drop(cp.ID)
		return false
	}
	return true
}

// scrapeConnProfile re-derives the connection profile — the same
// projection spawnSSH uses, since the scrape shares the multiplexed
// transport rather than owning a parallel one.
func scrapeConnProfile(row gen.SshProfile) conn.Profile {
	cp := conn.Profile{
		ID: strconv.FormatInt(row.ID, 10), Host: row.Host, Port: int(row.Port),
		User: row.User, AuthKind: row.AuthKind,
	}
	if row.SecretRef.Valid {
		cp.SecretRef = row.SecretRef.String
	}
	return cp
}
