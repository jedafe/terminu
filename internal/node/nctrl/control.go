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

// pairing is the durable control-plane identity evidence.
type pairing struct {
	Generation string `json:"generation"`
	Instance   string `json:"instance"`
	BootID     string `json:"boot_id"`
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

	// rendezvous ownership
	listener net.Listener
	rendAddr string

	// host process — nil when control restarted and adopts instead
	hostCmd *exec.Cmd

	// adoptingRestart is set when the durable pairing was reused —
	// no new host launches; the survivor dials in
	adoptingRestart bool

	// journal is the bounded metadata-only diagnostic journal — nil when
	// the open failed, because journal failure must never block control
	// truth (§15). Writes are best-effort single lines.
	journalWriter *journal.Writer

	// launchHostFn is the host-launch seam — production execs the same
	// binary detached; tests substitute an in-process host through the
	// same rendezvous, keeping the IPC path genuinely exercised
	launchHostFn func(ctx context.Context, generation, instance, rendezvous string) error

	// the current host IPC connection — one live generation initially
	hostMu   sync.Mutex
	hostConn *hostConn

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
	inventory  *hcontrol.HostInventory // final-part assembled logical inventory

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
		cfg:             cfg,
		store:           store,
		central:         central,
		keys:            keys,
		log:             log,
		generation:      gen,
		instance:        newInstance(),
		bootID:          nclient.BootID(),
		done:            make(chan struct{}),
		ackedTombstones: map[string]bool{},
		det:             newDetectState(),
		detStop:         make(chan struct{}),
		probes:          newProbeState(),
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

	// restart adoption: a persisted pairing for the SAME generation means
	// a surviving host may be retrying its rendezvous — reuse the exact
	// instance identity so the rendezvous name matches what it dials
	if p, err := c.loadPairing(); err == nil && p != nil && p.Generation == gen && p.BootID == c.bootID {
		c.instance = p.Instance
		c.adoptingRestart = true
		log.Info("control restart: adopting prior generation pairing", "instance", p.Instance)
	} else if p != nil && p.Generation == gen {
		// same binary, different boot: no survivor can exist — the
		// reboot took every process and the abstract socket with it.
		// Reusing the pairing would only wait out a pointless grace in
		// degraded truth; a fresh pairing launches the replacement now.
		log.Info("control restart after reboot: fresh pairing, no adoption wait")
	}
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
	p := pairing{Generation: c.generation, Instance: c.instance, BootID: c.bootID}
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

// rendezvousName is the Linux abstract socket name for this instance.
func rendezvousName(instance string) string {
	return "\x00terminu-node-control-" + instance
}

// Run executes the control lifecycle: rendezvous ownership, host
// launch/adoption, then the machine client loop. It blocks until shutdown.
func (c *Control) Run(ctx context.Context) error {
	// rendezvous first — hosts cannot connect before the listener exists
	addr := rendezvousName(c.instance)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return fmt.Errorf("rendezvous listen: %w", err)
	}
	c.listener = l
	c.rendAddr = addr
	defer l.Close()
	c.log.Info("rendezvous owned", "instance", c.instance, "generation", c.generation)

	go c.acceptLoop()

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

	// adoption discipline: look for a surviving host of the same
	// generation before launching a new one. Control restart uses the
	// same instance rendezvous only when the state directory proves the
	// pairing; a cold control start launches fresh.
	if err := c.launchHost(ctx); err != nil {
		return fmt.Errorf("host launch: %w", err)
	}

	// adoption grace: resolve the local picture before dialing central —
	// runtime truth may not race ahead of what control actually owns.
	// The bounded grace is the spec's formula: host handshake timeout
	// plus two maximum reconnect-backoff intervals — the survivor's
	// worst-case redial cadence, never an invented constant.
	grace := time.Duration(c.cfg.HandshakeTimeoutS)*time.Second +
		2*time.Duration(c.cfg.ReconnectMaxS)*time.Second
	deadline := time.Now().Add(grace)
	for !c.hostAdopted() && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !c.hostAdopted() {
		c.log.Warn("host adoption grace expired — central connection proceeds with degraded truth")
		c.jlog("host_adoption_grace_expired instance=%s", c.instance)
	} else {
		c.jlog("host_adopted instance=%s", c.instance)
	}

	return c.machineLoop(ctx)
}

// hostAdopted reports whether the live generation has completed inventory.
func (c *Control) hostAdopted() bool {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	return c.hostConn != nil && c.hostConn.inventory != nil
}

// launchHost starts the PTY host through the configured launcher seam —
// production's detached child is never in control's
// lifetime cgroup path semantics: KillMode=process under systemd means
// control restarts must not sweep the host; in-process launching keeps
// them independent because the host is its own process with its own
// lifecycle loop.
func (c *Control) launchHost(ctx context.Context) error {
	if c.adoptingRestart {
		// a surviving host of this exact generation-instance retries the
		// rendezvous we now own — launching a second copy would fork the
		// generation into competing instances
		c.log.Info("awaiting surviving host adoption", "instance", c.instance)
		c.jlog("host_adoption_await instance=%s", c.instance)
		return nil
	}
	if err := c.savePairing(); err != nil {
		return fmt.Errorf("pairing persistence before launch: %w", err)
	}
	if c.launchHostFn != nil {
		err := c.launchHostFn(ctx, c.generation, c.instance, c.rendAddr)
		c.jlog("host_launch generation=%s instance=%s err=%v", c.generation, c.instance, err != nil)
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
		if err := launchHostSystemd(ctx, exe, c.generation, c.instance, c.rendAddr, c.cfg.StateDir); err != nil {
			return err
		}
		c.log.Info("pty-host launched as transient user service", "generation", c.generation)
		return nil
	}
	cmd := exec.Command(exe, "pty-host", c.generation, c.instance, c.rendAddr)
	cmd.Stdout = nil
	cmd.Stderr = nil
	// detach: the host must survive control death — no process-group kill
	// propagation from control's own termination
	cmd.SysProcAttr = sysProcAttrDetach()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("pty-host start: %w", err)
	}
	c.hostCmd = cmd
	c.log.Info("pty-host launched", "pid", cmd.Process.Pid, "generation", c.generation)
	// reap in background — a dead host with live control is a crash
	// boundary the inventory/host_status path reports honestly
	go func() {
		_ = cmd.Wait()
		c.log.Warn("pty-host exited", "generation", c.generation)
		c.jlog("host_exited generation=%s instance=%s", c.generation, c.instance)
		c.hostDied()
	}()
	return nil
}

// hostDied records the group-failure boundary — the machine inventory and
// host_status evidence carry it rather than inventing host survival.
func (c *Control) hostDied() {
	c.hostMu.Lock()
	if c.hostConn != nil {
		c.hostConn.conn.Close()
		c.hostConn = nil
	}
	c.hostMu.Unlock()
}

// Shutdown stops the control plane — hosts keep PTYs alive by design.
func (c *Control) Shutdown() {
	c.once.Do(func() {
		close(c.done)
		if c.listener != nil {
			c.listener.Close()
		}
		c.hostMu.Lock()
		if c.hostConn != nil {
			c.hostConn.conn.Close()
		}
		c.hostMu.Unlock()
	})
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
