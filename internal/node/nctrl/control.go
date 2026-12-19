// Ref: .teos/sections/15-remote-node-daemon.md — node-control plane.
// Control owns the rendezvous listeners, launches/adopts host generations,
// and runs the machine client. PTY hosts never die with control; control
// restart adopts them through the same-instance rendezvous before dialing
// central — runtime truth never claims central visibility before the
// local adoption picture is resolved.
package nctrl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/node/binding"
	"github.com/jedafe/terminu/internal/node/buildinfo"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/journal"
	"github.com/jedafe/terminu/internal/node/nclient"
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"golang.org/x/sys/unix"
)

// pairingFile records the durable generation-instance-rendezvous triple —
// control restart with the same binary re-listens on the same rendezvous
// so surviving hosts re-adopt instead of orphaning live PTYs.
const pairingFile = "control.json"

// pairing is the durable control-plane identity evidence. The rendezvous
// is recorded exactly rather than rederived — control never guesses what
// a survivor dials, and the name format stays free to evolve without
// stranding same-boot adoption across upgrades.
type pairing struct {
	Generation string `json:"generation"`
	Instance   string `json:"instance"`
	BootID     string `json:"boot_id"`
	Rendezvous string `json:"rendezvous,omitempty"`
}

// Control is the node-control daemon state machine.
type Control struct {
	cfg     nodecfg.Config
	store   *binding.Store
	central *binding.Central
	keys    *binding.Keys
	keysMu  sync.RWMutex
	log     *slog.Logger

	// generation identity — deterministic from the binary content and
	// protocol; rollback recreates the same key honestly
	generation string
	instance   string
	bootID     string

	// detection evaluation — coalescing gate-event pipeline; the single
	// worker goroutine owns adapter evaluation
	det     *detectState
	detStop chan struct{}
	detWg   sync.WaitGroup

	// probe licensing — exact-executable pin evidence under central permit
	probes *probeState

	// insert classification — pending invocation registry (ADR-015
	// amendment): base evidence is the host's plane, composer escalation
	// is detection's, and this is the correlation state between them
	cls *classifyState

	// rendAddr is the current generation instance's exact rendezvous —
	// recorded into the pairing at launch so restart adoption reads
	// evidence rather than rederiving a possibly-evolved name format
	rendAddr string

	// multi-generation host management (§15): control owns one
	// rendezvous listener per generation instance — launched or adopted —
	// and manages every same-boot surviving generation until it drains.
	// The one-generation model stranded sessions across upgrades; the
	// drain model keeps old generations managed-but-retiring while new
	// spawns land on the current generation only.
	listenMu  sync.Mutex
	listeners map[string]net.Listener // instance → rendezvous listener

	// hostCmds tracks directly-launched host processes for crash-boundary
	// evidence — systemd-launched and adopted hosts have no child handle
	hostCmds map[string]*exec.Cmd

	// generationOverride is the test seam for upgrade simulation — the
	// production measurement is binary-content-derived; a test control
	// can present as a different build generation. Must be set before Run.
	generationOverride string

	// journal is the bounded metadata-only diagnostic journal — nil when
	// the open failed, because journal failure must never block control
	// truth (§15). Writes are best-effort single lines.
	journalWriter *journal.Writer

	// launchHostFn is the host-launch seam — production execs the same
	// binary detached; tests substitute an in-process host through the
	// same rendezvous, keeping the IPC path genuinely exercised
	launchHostFn func(ctx context.Context, generation, instance, rendezvous string) error

	// live host IPC connections keyed generation+"/"+instance — every
	// adopted or launched generation with an active control link
	hostMu sync.Mutex
	hosts  map[string]*hostConn

	// genEvidence is control's truth about generation instances without a
	// live control link: adopting candidates, contradiction-unmanaged
	// generations, boot/process death evidence. Entries persist for
	// inventory reporting until central acknowledgment retires them.
	genEvMu sync.Mutex
	genEv   map[string]*genEvidence

	// pendingSpawns routes frames for sessions whose spawn is dispatched
	// but not yet accepted — the ordered-stream guarantee makes the
	// target host correct before acceptance truth returns
	pendingMu     sync.Mutex
	pendingSpawns map[string]*hostConn

	// retiredTombstones carries exit evidence scanned from dead/retired
	// generations' durable files — reported until central-acked, then the
	// files are deleted per the acknowledgment contract
	retiredMu         sync.Mutex
	retiredTombstones map[string]*scannedTombstone // session → evidence

	// machine channel state — the live incarnation or nil
	mcMu  sync.Mutex
	mconn *mc

	// ackedTombstones filters central-acknowledged exit evidence out of
	// future inventories — the acknowledgment path that lets node-side
	// evidence retire once central durability covers it
	ackedMu         sync.Mutex
	ackedTombstones map[string]bool

	// shutdown
	done chan struct{}
	once sync.Once
}

// hostConn is one adopted host's IPC state.
type hostConn struct {
	conn       *hcontrol.Conn
	generation string
	instance   string
	protocol   int                     // selected host-control protocol for this incarnation
	inventory  *hcontrol.HostInventory // final-part assembled logical inventory
	retiring   bool                    // drain-only — never a spawn target

	mu       sync.Mutex
	sessions map[string]*hcontrol.InventorySession
	// exits tracks host-reported session death — sessions leave the live
	// picture and their tombstone evidence enters the exit picture
	exits   map[string]*hcontrol.Exit
	writeMu sync.Mutex // serialized frame writes
}

// noteSpawned records spawn truth in the live picture — a session the
// host accepted is inventory-relevant even before any stream state.
func (h *hostConn) noteSpawned(f *hcontrol.SpawnResult) {
	if f.Outcome != "spawned" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.sessions[f.SessionID]; !ok {
		h.sessions[f.SessionID] = &hcontrol.InventorySession{SessionID: f.SessionID}
	}
}

// noteStreamState refreshes position/epoch truth — machine inventory
// positions are current stream facts, never stale adoption values.
func (h *hostConn) noteStreamState(f *hcontrol.StreamState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.sessions[f.SessionID]
	if !ok {
		s = &hcontrol.InventorySession{SessionID: f.SessionID}
		h.sessions[f.SessionID] = s
	}
	s.Cols = f.Cols
	s.Rows = f.Rows
	s.BaseSeq = f.BaseSeq
	s.NextSeq = f.NextSeq
	s.InputEpoch = f.InputEpoch
	s.InputSeen = f.InputSeen
	s.InputApplied = f.InputApplied
	s.InputFinal = f.InputFinal
	s.InputFinalEvictedThrough = f.InputFinalEvictedThrough
}

// noteExited moves session truth from the live picture into exit
// evidence — machine inventory reports the tombstone shape.
func (h *hostConn) noteExited(f *hcontrol.Exit) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, f.SessionID)
	h.exits[f.SessionID] = f
}

// livePicture snapshots the current session/exit truth for machine
// inventory assembly — never the stale adoption-time snapshot alone.
func (h *hostConn) livePicture() (sessions []*hcontrol.InventorySession, exits []*hcontrol.Exit) {
	h.mu.Lock()
	defer h.mu.Unlock()
	base := map[string]bool{}
	for _, s := range h.sessions {
		cp := *s
		sessions = append(sessions, &cp)
		base[s.SessionID] = true
	}
	// adoption-inventory sessions not yet mutated are already in the map
	// above — the map IS the full live picture
	for _, e := range h.exits {
		exits = append(exits, e)
	}
	return sessions, exits
}

// New prepares the control plane — no sockets or processes yet.
func New(cfg nodecfg.Config, store *binding.Store, central *binding.Central, keys *binding.Keys, log *slog.Logger) (*Control, error) {
	gen, err := generationKey()
	if err != nil {
		return nil, fmt.Errorf("generation measurement: %w", err)
	}
	c := &Control{
		cfg:               cfg,
		store:             store,
		central:           central,
		keys:              keys,
		log:               log,
		generation:        gen,
		instance:          newInstance(),
		bootID:            nclient.BootID(),
		done:              make(chan struct{}),
		ackedTombstones:   map[string]bool{},
		det:               newDetectState(),
		detStop:           make(chan struct{}),
		probes:            newProbeState(),
		cls:               newClassifyState(),
		listeners:         map[string]net.Listener{},
		hostCmds:          map[string]*exec.Cmd{},
		hosts:             map[string]*hostConn{},
		genEv:             map[string]*genEvidence{},
		retiredTombstones: map[string]*scannedTombstone{},
		pendingSpawns:     map[string]*hostConn{},
	}
	// the diagnostic journal opens at construction — bounded, rotating,
	// metadata-only. Open failure degrades to journalless operation with
	// the fact in the operator log, never a control-truth blocker.
	if jw, err := journal.Open(journalPath(cfg, "control"), "control", cfg.JournalMaxKB, cfg.JournalMaxFiles); err != nil {
		log.Warn("diagnostic journal unavailable — control continues without it", "err", err)
	} else {
		c.journalWriter = jw
	}
	c.jlog("control_start generation=%s instance=%s boot_id=%s", c.generation, c.instance, c.bootID)

	return c, nil
}

// loadPairing reads the durable pairing — absent means cold start.
func (c *Control) loadPairing() (*pairing, error) {
	buf, err := os.ReadFile(filepath.Join(c.cfg.StateDir, pairingFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p pairing
	if err := json.Unmarshal(buf, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// savePairing persists the pairing atomically before launch — a control
// crash after launch but before persistence must not orphan the host.
func (c *Control) savePairing() error {
	p := pairing{Generation: c.generation, Instance: c.instance, BootID: c.bootID, Rendezvous: c.rendAddr}
	buf, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.cfg.StateDir, pairingFile+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0600); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(c.cfg.StateDir, pairingFile))
}

func newInstance() string {
	buf := make([]byte, 8)
	if _, err := randRead(buf); err != nil {
		panic(err)
	}
	return "hi_" + hex.EncodeToString(buf)
}

var randRead = func(b []byte) (int, error) {
	return unix.Getrandom(b, 0)
}

// generationKey is the deterministic build/protocol generation identity:
// hash of the exact binary content plus the host protocol range. Control
// measures pre-launch; a host reporting a mismatch is a contradiction,
// never silent adoption.
func generationKey() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err == nil {
		exe = resolved
	}
	f, err := os.Open(exe)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	fmt.Fprintf(h, "|hostproto:%d-%d", hcontrol.ProtoMin, hcontrol.ProtoMax)
	sum := h.Sum(nil)
	return "g_" + hex.EncodeToString(sum[:8]), nil
}

// rendezvousName is the spec-shaped Linux abstract socket name — node
// identity, generation key, and the random instance component — so live
// socket diagnostics carry exact ownership truth. Legacy instances used
// the instance-only shape; adoption never rederives names, it reads the
// recorded rendezvous evidence, so the formats coexist across upgrades.
func rendezvousNameFor(nodeID, generation, instance string) string {
	return "\x00terminu-node-" + nodeID + "-" + generation + "-" + instance
}

// legacyRendezvousName is the pre-multi-generation instance-only shape —
// kept solely for same-boot adoption of hosts launched before the naming
// gained generation/node identity.
func legacyRendezvousName(instance string) string {
	return "\x00terminu-node-control-" + instance
}

// Run executes the control lifecycle: generation-evidence scan, rendezvous
// ownership per adoptable instance, host launch/adoption, then the machine
// client loop. It blocks until shutdown.
func (c *Control) Run(ctx context.Context) error {
	// the test seam resolves before any generation-keyed decision —
	// production never overrides; upgrade simulation requires it
	if c.generationOverride != "" {
		c.generation = c.generationOverride
	}

	// multi-generation startup (§15): scan durable host evidence first —
	// every same-boot generation instance with runtime proof is an
	// adoption candidate and gets its exact rendezvous listener recreated
	// BEFORE any launch decision, so survivors never redial into absence.
	candidates, deadBoot, retired := c.scanHostEvidence()
	for _, rr := range retired {
		// drained and exited by design — terminal retiring evidence with
		// zero sessions is exactly what central acknowledgment retires;
		// its durable tombstones are the exit truth that must reconcile
		c.noteEvidence(&genEvidence{
			Generation: rr.Generation, Instance: rr.Instance,
			State: hcontrol.LifecycleRetiring, BootID: rr.BootID, Build: rr.Build,
			ProtoMin: rr.ProtoMin, ProtoMax: rr.ProtoMax, PID: rr.PID,
		})
		c.scanRetiredTombstones(filepath.Join(c.cfg.StateDir, "hosts", rr.Generation+"-"+rr.Instance), rr.Generation, rr.Instance)
	}
	for _, rr := range deadBoot {
		c.noteEvidence(&genEvidence{
			Generation: rr.Generation, Instance: rr.Instance,
			State: "dead_on_older_boot", BootID: rr.BootID, Build: rr.Build,
			ProtoMin: rr.ProtoMin, ProtoMax: rr.ProtoMax, PID: rr.PID,
		})
		// the reboot took the host with everything else — its durable
		// tombstones are the only exit truth central can still reconcile
		c.scanRetiredTombstones(filepath.Join(c.cfg.StateDir, "hosts", rr.Generation+"-"+rr.Instance), rr.Generation, rr.Instance)
	}

	// the pairing is control's own launch-intent record: same generation
	// plus same boot means a survivor may be retrying its rendezvous
	var pairingInstance string
	if p, err := c.loadPairing(); err == nil && p != nil && p.Generation == c.generation && p.BootID == c.bootID {
		pairingInstance = p.Instance
		c.log.Info("control restart: adopting prior generation pairing", "instance", p.Instance)
	}

	// adoption candidates: runtime-evidenced same-boot generations, plus
	// the pairing instance when it lacks runtime proof (the host may have
	// died before its first write — evidence of nothing owned). The
	// rendezvous is always the recorded evidence — a legacy-format name
	// for pre-migration pairings, never a rederived guess.
	var pairingRendezvous string
	if p, err := c.loadPairing(); err == nil && p != nil && p.Generation == c.generation && p.BootID == c.bootID {
		pairingRendezvous = p.Rendezvous
	}
	type candidate struct {
		generation, instance, rendezvous string
		rr                               *runtimeRecord
	}
	seen := map[string]bool{}
	var adopting []candidate
	for _, rr := range candidates {
		key := genKey(rr.Generation, rr.Instance)
		if seen[key] {
			continue
		}
		seen[key] = true
		adopting = append(adopting, candidate{rr.Generation, rr.Instance, rr.Rendezvous, rr})
	}
	if pairingInstance != "" && !seen[genKey(c.generation, pairingInstance)] {
		rv := pairingRendezvous
		if rv == "" {
			rv = legacyRendezvousName(pairingInstance)
		}
		adopting = append(adopting, candidate{c.generation, pairingInstance, rv, nil})
		seen[genKey(c.generation, pairingInstance)] = true
	}

	// listeners first — survivors redial against absence otherwise
	currentAdopting := false
	for _, cand := range adopting {
		if cand.rendezvous == "" {
			continue // no recorded rendezvous is no adoption path — honest absence
		}
		if _, err := c.listenInstance(cand.instance, cand.rendezvous); err != nil {
			return err
		}
		ev := &genEvidence{
			Generation: cand.generation, Instance: cand.instance,
			State: "adopting", BootID: c.bootID,
		}
		if cand.rr != nil {
			ev.Build = cand.rr.Build
			ev.ProtoMin = cand.rr.ProtoMin
			ev.ProtoMax = cand.rr.ProtoMax
			ev.PID = cand.rr.PID
			ev.Rendezvous = cand.rr.Rendezvous
		}
		c.noteEvidence(ev)
		if cand.generation == c.generation {
			currentAdopting = true
		}
	}
	defer func() {
		c.listenMu.Lock()
		for _, l := range c.listeners {
			l.Close()
		}
		c.listenMu.Unlock()
	}()

	// detection evaluation worker — single goroutine, latest-state
	// coalescing is structural (one pending evaluation per session)
	c.detWg.Add(1)
	go func() {
		defer c.detWg.Done()
		c.detectionWorker(c.detStop)
	}()
	defer func() {
		close(c.detStop)
		c.detWg.Wait()
	}()

	// cold start: no current-generation survivor exists — launch fresh.
	// When a current-generation candidate is adopting, control waits:
	// launching a competing instance would fork the generation.
	if !currentAdopting {
		if err := c.launchHost(ctx); err != nil {
			return fmt.Errorf("host launch: %w", err)
		}
	}

	// adoption grace: resolve the local picture before dialing central —
	// runtime truth may not race ahead of what control actually owns.
	// The bounded grace is the spec's formula: host handshake timeout
	// plus two maximum reconnect-backoff intervals — the survivor's
	// worst-case redial cadence, never an invented constant. Resolution
	// completes early once every candidate has adopted or degraded.
	grace := time.Duration(c.cfg.HandshakeTimeoutS)*time.Second +
		2*time.Duration(c.cfg.ReconnectMaxS)*time.Second
	deadline := time.Now().Add(grace)
	for !c.adoptionResolved() && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	// unresolved candidates degrade by validated process truth: a dead
	// PID is crash evidence; a live process that never handshook is
	// unmanaged — never spawned into, never signaled by implication
	for _, ev := range c.evidenceSnapshot() {
		if ev.State != "adopting" {
			continue
		}
		if ev.PID != 0 && !processLive(ev.PID) {
			ev.State = "dead_crashed"
			c.noteEvidence(ev)
			c.scanRetiredTombstones(filepath.Join(c.cfg.StateDir, "hosts", ev.Generation+"-"+ev.Instance), ev.Generation, ev.Instance)
			c.jlog("generation_dead_crashed generation=%s instance=%s", ev.Generation, ev.Instance)
		} else {
			ev.State = "unmanaged"
			c.noteEvidence(ev)
			c.jlog("generation_unmanaged generation=%s instance=%s reason=adoption_timeout", ev.Generation, ev.Instance)
			c.log.Warn("generation adoption timed out — unmanaged, never re-owned",
				"generation", ev.Generation, "instance", ev.Instance)
		}
	}

	// the current generation failed to adopt or was never launched into
	// a surviving instance — launch the replacement now. Old unmanaged
	// instances keep their sessions unowned; the fresh instance is a
	// distinct generation instance, never a second owner.
	if c.placementHost() == nil {
		if err := c.launchHost(ctx); err != nil {
			c.log.Warn("post-grace host launch failed — degraded but honest", "err", err)
		}
	}

	return c.machineLoop(ctx)
}

// launchHost starts a fresh instance of the current generation through
// the configured launcher seam — production's detached child is never in
// control's lifetime cgroup path semantics: KillMode=process under
// systemd means control restarts must not sweep the host; in-process
// launching keeps them independent because the host is its own process
// with its own lifecycle loop. Each launch allocates a fresh random
// instance and its own rendezvous — a stale or crashed instance is never
// mistaken for the live one.
func (c *Control) launchHost(ctx context.Context) error {
	instance := newInstance()
	nodeID := ""
	if c.central != nil {
		nodeID = c.central.NodeID
	}
	rendAddr := rendezvousNameFor(nodeID, c.generation, instance)
	if _, err := c.listenInstance(instance, rendAddr); err != nil {
		return err
	}
	c.rendAddr = rendAddr
	// the pairing records the current-generation launch intent — restart
	// adoption keys on it before any runtime proof can exist
	c.instance = instance
	if err := c.savePairing(); err != nil {
		return fmt.Errorf("pairing persistence before launch: %w", err)
	}
	c.noteEvidence(&genEvidence{
		Generation: c.generation, Instance: instance,
		State: "adopting", BootID: c.bootID,
	})
	if c.launchHostFn != nil {
		err := c.launchHostFn(ctx, c.generation, instance, rendAddr)
		c.jlog("host_launch generation=%s instance=%s err=%v", c.generation, instance, err != nil)
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// the user manager — not node-control — should parent host generations
	// where it exists (§15): a systemd-user install gets transient-service
	// hosts with correct environment propagation; elsewhere the detached
	// direct exec is the fallback mode the spec calls manual/fallback
	if systemdUserAvailable() {
		if err := launchHostSystemd(ctx, exe, c.generation, instance, rendAddr, c.cfg.StateDir); err != nil {
			return err
		}
		c.log.Info("pty-host launched as transient user service", "generation", c.generation, "instance", instance)
		return nil
	}
	cmd := exec.Command(exe, "pty-host", c.generation, instance, rendAddr)
	cmd.Stdout = nil
	cmd.Stderr = nil
	// detach: the host must survive control death — no process-group kill
	// propagation from control's own termination
	cmd.SysProcAttr = sysProcAttrDetach()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("pty-host start: %w", err)
	}
	c.hostCmds[instance] = cmd
	c.log.Info("pty-host launched", "pid", cmd.Process.Pid, "generation", c.generation, "instance", instance)
	// reap in background — a dead host with live control is a crash
	// boundary the inventory/host_status path reports honestly
	go func() {
		_ = cmd.Wait()
		c.log.Warn("pty-host exited", "generation", c.generation, "instance", instance)
		c.jlog("host_exited generation=%s instance=%s", c.generation, instance)
		c.hostDied(c.generation, instance)
	}()
	return nil
}

// hostDied records the group-failure boundary — the machine inventory and
// host_status evidence carry it rather than inventing host survival.
func (c *Control) hostDied(generation, instance string) {
	key := genKey(generation, instance)
	c.hostMu.Lock()
	if h, ok := c.hosts[key]; ok {
		h.conn.Close()
		delete(c.hosts, key)
	}
	c.hostMu.Unlock()
}

// Shutdown stops the control plane — hosts keep PTYs alive by design.
// Closing the listeners is exactly what makes the abstract rendezvous
// names evaporate so a restarting control rebinds cleanly while
// surviving hosts keep retrying.
func (c *Control) Shutdown() {
	c.once.Do(func() {
		close(c.done)
		c.listenMu.Lock()
		for _, l := range c.listeners {
			l.Close()
		}
		c.listenMu.Unlock()
		c.hostMu.Lock()
		for _, h := range c.hosts {
			h.conn.Close()
		}
		c.hostMu.Unlock()
	})
}

// SetGenerationForTest overrides the measured build generation — the
// upgrade-drain simulation seam. Must be called before Run; production
// never overrides because generation identity is binary truth.
func (c *Control) SetGenerationForTest(generation string) {
	c.generationOverride = generation
}

// version is the node build fact reported in handshakes/inventory.
func version() string { return buildinfo.Version }

// SetHostLauncher overrides the host-launch seam — test-only injection.
func (c *Control) SetHostLauncher(f func(ctx context.Context, generation, instance, rendezvous string) error) {
	c.launchHostFn = f
}

// journalPath standardizes per-plane journal naming.
func journalPath(cfg nodecfg.Config, plane string) string {
	return filepath.Join(cfg.StateDir, "journals", plane)
}

// jlog appends one bounded metadata line — event name plus key=value
// facts, never payloads, secrets, or argv/env values. Best-effort per
// spec: journal write failure is itself degradation evidence in the
// operator log once, never a control-truth blocker.
func (c *Control) jlog(format string, args ...any) {
	if c.journalWriter == nil {
		return
	}
	line := time.Now().UTC().Format(time.RFC3339) + " " + fmt.Sprintf(format, args...) + "\n"
	if len(line) > 512 {
		line = line[:512] + "\n" // hard line bound — metadata stays metadata
	}
	if _, err := c.journalWriter.Write([]byte(line)); err != nil {
		c.log.Warn("diagnostic journal write failed", "err", err)
	}
}
