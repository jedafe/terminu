// Ref: .teos/sections/15-remote-node-daemon.md — host generation lifecycle.
// Multi-generation management: control scans durable host evidence at
// startup, recreates one rendezvous listener per adoptable same-boot
// generation instance, and manages every generation until drain —
// non-current generations adopt as retiring: fully managed for existing
// sessions, never receiving new spawns, exiting when empty.
package nctrl

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/jedafe/terminu/internal/node/hcontrol"
)

// genKey identifies one generation instance across the control plane.
func genKey(generation, instance string) string { return generation + "/" + instance }

// genEvidence is control's truth about a generation instance with no
// live control link. States: adopting (listener up, handshake pending),
// unmanaged (contradiction/timeout — never spawned into, never signaled),
// dead_crashed (process validated dead same boot), dead_on_older_boot,
// retired (drained and exited clean — tombstone evidence may remain).
type genEvidence struct {
	Generation string
	Instance   string
	State      string
	BootID     string
	Build      string
	ProtoMin   int
	ProtoMax   int
	Rendezvous string
	PID        int
}

// scannedTombstone is exit evidence re-read from a dead/retired
// generation's durable files — central reconciliation truth across
// control restarts, exactly the host-loss indistinguishability the
// tombstone-before-retire contract exists to prevent.
type scannedTombstone struct {
	SessionID   string
	Generation  string
	Instance    string
	Outcome     string
	CodePresent bool
	Code        int
	ExitTimeMS  int64
	BaseSeq     uint64
	NextSeq     uint64
	hostDir     string // evidence location — deletion target after ack
}

// runtimeRecord mirrors the host-written runtime.json facts control
// needs for adoption validation — the host's own identity proof.
type runtimeRecord struct {
	Generation  string `json:"generation"`
	Instance    string `json:"instance"`
	PID         int    `json:"pid"`
	BootID      string `json:"boot_id"`
	Build       string `json:"build"`
	ProtoMin    int    `json:"proto_min"`
	ProtoMax    int    `json:"proto_max"`
	Rendezvous  string `json:"rendezvous"`
	StartTimeMS int64  `json:"start_time_ms"`
}

// hostRuntimeFile is the host-owned identity record name within each
// generation metadata directory.
const hostRuntimeFile = "runtime.json"

// scanHostEvidence reads state/hosts/ — every generation instance with
// durable evidence, classified by boot truth. Same-boot records are
// adoption candidates; older-boot records are reboot-death evidence and
// never adoption candidates regardless of surviving socket state.
func (c *Control) scanHostEvidence() (candidates, deadBoot, retired []*runtimeRecord) {
	root := filepath.Join(c.cfg.StateDir, "hosts")
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, nil, nil // absent root means no host ever ran — cold start
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		buf, err := os.ReadFile(filepath.Join(dir, hostRuntimeFile))
		if err != nil {
			continue // unlaunched or corrupt — no adoptable truth in it
		}
		var rr runtimeRecord
		if err := json.Unmarshal(buf, &rr); err != nil {
			continue
		}
		if rr.Generation == "" || rr.Instance == "" || rr.Rendezvous == "" {
			continue
		}
		// the retirement marker is clean-drain proof: the host exited by
		// design and will never redial — it is terminal retiring evidence,
		// never an adoption candidate, whatever the boot arithmetic says
		if _, err := os.Stat(filepath.Join(dir, "retired.json")); err == nil {
			retired = append(retired, &rr)
			continue
		}
		if rr.BootID == c.bootID {
			candidates = append(candidates, &rr)
		} else {
			deadBoot = append(deadBoot, &rr)
		}
	}
	return candidates, deadBoot, retired
}

// scanRetiredTombstones re-reads exit evidence for generations no live
// host owns — the dead/retired file residue central must still reconcile.
// Files are the host-written hcontrol.Tombstone shape exactly.
func (c *Control) scanRetiredTombstones(dir, generation, instance string) {
	entries, err := os.ReadDir(filepath.Join(dir, "tombstones"))
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		buf, err := os.ReadFile(filepath.Join(dir, "tombstones", e.Name()))
		if err != nil {
			continue
		}
		var tf hcontrol.Tombstone
		if err := json.Unmarshal(buf, &tf); err != nil || tf.SessionID == "" {
			continue
		}
		code := 0
		if tf.Code != nil {
			code = *tf.Code
		}
		c.retiredMu.Lock()
		c.retiredTombstones[tf.SessionID] = &scannedTombstone{
			SessionID: tf.SessionID, Generation: generation, Instance: instance,
			Outcome: tf.Outcome, CodePresent: tf.CodePresent, Code: code,
			ExitTimeMS: tf.ExitTimeMS, BaseSeq: tf.BaseSeq, NextSeq: tf.NextSeq,
			hostDir: dir,
		}
		c.retiredMu.Unlock()
	}
}

// listenInstance opens (or returns the existing) rendezvous listener for
// one instance at its exact recorded address — control owns exactly one
// per generation instance, and the address is always evidence (runtime
// record, pairing record, or fresh launch computation), never a guess.
func (c *Control) listenInstance(instance, addr string) (net.Listener, error) {
	c.listenMu.Lock()
	defer c.listenMu.Unlock()
	if l, ok := c.listeners[instance]; ok {
		return l, nil
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: addr, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("rendezvous listen %s: %w", instance, err)
	}
	c.listeners[instance] = l
	go c.acceptLoop(l)
	return l, nil
}

// noteEvidence upserts generation evidence — inventory reporting truth.
func (c *Control) noteEvidence(ev *genEvidence) {
	c.genEvMu.Lock()
	c.genEv[genKey(ev.Generation, ev.Instance)] = ev
	c.genEvMu.Unlock()
}

// dropEvidence retires an entry — central acknowledgment or live adoption
// replaces the evidence with the stronger connected truth.
func (c *Control) dropEvidence(generation, instance string) {
	c.genEvMu.Lock()
	delete(c.genEv, genKey(generation, instance))
	c.genEvMu.Unlock()
}

// evidenceSnapshot copies the evidence map for inventory assembly.
func (c *Control) evidenceSnapshot() []*genEvidence {
	c.genEvMu.Lock()
	out := make([]*genEvidence, 0, len(c.genEv))
	for _, ev := range c.genEv {
		cp := *ev
		out = append(out, &cp)
	}
	c.genEvMu.Unlock()
	return out
}

// liveHostsSnapshot copies the connected-host set for routing/inventory.
func (c *Control) liveHostsSnapshot() []*hostConn {
	c.hostMu.Lock()
	out := make([]*hostConn, 0, len(c.hosts))
	for _, h := range c.hosts {
		out = append(out, h)
	}
	c.hostMu.Unlock()
	return out
}

// hostForSession routes a session-scoped instruction to its owning
// generation — multi-generation management means the current generation
// never claims ownership of sessions another generation hosts. Sessions
// whose spawn is still in flight route to the host the spawn was
// dispatched to: the ordered IPC stream applies the spawn before any
// subsequent frame, so forwarding preserves exactly the ordering
// guarantee the single-stream contract relies on. Dropping pre-acceptance
// input instead would lose operator keystrokes the host was about to own.
func (c *Control) hostForSession(sessionID string) *hostConn {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	for _, h := range c.hosts {
		h.mu.Lock()
		_, live := h.sessions[sessionID]
		h.mu.Unlock()
		if live {
			return h
		}
	}
	c.pendingMu.Lock()
	host := c.pendingSpawns[sessionID]
	c.pendingMu.Unlock()
	return host
}

// noteSpawnDispatched records spawn-in-flight routing ownership — the
// host ordering guarantee covers application; acceptance or failure
// resolves the entry out of the pending map.
func (c *Control) noteSpawnDispatched(sessionID string, host *hostConn) {
	c.pendingMu.Lock()
	c.pendingSpawns[sessionID] = host
	c.pendingMu.Unlock()
}

// resolveSpawnPending clears in-flight routing once acceptance truth
// arrives — success moves the session into the live picture, failure
// ends all routing honestly.
func (c *Control) resolveSpawnPending(sessionID string) {
	c.pendingMu.Lock()
	delete(c.pendingSpawns, sessionID)
	c.pendingMu.Unlock()
}

// placementHost selects the spawn target: a live, non-retiring,
// current-key generation — never a retiring or non-current one even
// when wire-compatible, because security exposure is a build property.
func (c *Control) placementHost() *hostConn {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	var best *hostConn
	for _, h := range c.hosts {
		if h.generation != c.generation || h.retiring {
			continue
		}
		if best == nil || h.instance < best.instance {
			best = h
		}
	}
	return best
}

// adoptionResolved reports whether every adopting candidate has resolved
// — live-connected or degraded to unmanaged/dead — the grace boundary.
func (c *Control) adoptionResolved() bool {
	c.genEvMu.Lock()
	defer c.genEvMu.Unlock()
	for _, ev := range c.genEv {
		if ev.State == "adopting" {
			return false
		}
	}
	return true
}

// processLive validates same-boot process existence for the dead/unmanaged
// classification — evidence precision, never a signal decision.
var processLive = func(pid int) bool {
	if pid <= 0 {
		return false
	}
	_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	return err == nil
}

// retireAdoptedHost marks a non-current generation retiring and sends the
// drain instruction — management continues for existing sessions exactly
// as wire compatibility allows; no new spawn ever lands there.
func (c *Control) retireAdoptedHost(h *hostConn) {
	h.retiring = true
	h.writeControl(&hcontrol.RetireWhenEmpty{
		Envelope: hcontrol.Envelope{V: 1, Type: hcontrol.TRetireWhenEmpty},
	})
	c.jlog("generation_retiring generation=%s instance=%s", h.generation, h.instance)
	c.log.Info("non-current generation draining — managed, never re-spawned",
		"generation", h.generation, "instance", h.instance, "current", c.generation)
}

var errNoRuntimeEvidence = errors.New("no runtime evidence")

// retireGenerationMetadata deletes a dead/empty generation's metadata
// directory once central acknowledgment covers it — the spec's exact
// contract: generations_acked is the only deletion license, and only
// after dependent tombstone evidence is acknowledged too. Deletion is
// path-validated against the exact generation directory shape; anything
// unexpected is left in place rather than risk a broader removal.
func (c *Control) retireGenerationMetadata(generation, instance string) {
	// dependent tombstone evidence still unacked blocks deletion — the
	// scan index is control's own truth about what files remain needed
	c.retiredMu.Lock()
	dir := ""
	for _, st := range c.retiredTombstones {
		if st.Generation == generation && st.Instance == instance {
			dir = st.hostDir
		}
	}
	if dir != "" {
		c.retiredMu.Unlock()
		return // unacked dependent evidence remains — not yet deletable
	}
	c.retiredMu.Unlock()

	// a still-connected generation is never deletion-eligible regardless
	// of what acknowledgment arrived — live evidence is host-owned truth
	c.hostMu.Lock()
	_, connected := c.hosts[genKey(generation, instance)]
	c.hostMu.Unlock()
	if connected {
		return
	}

	name := generation + "-" + instance
	if strings.ContainsAny(name, "/\x00") || strings.Contains(name, "..") {
		return
	}
	root := filepath.Join(c.cfg.StateDir, "hosts")
	target := filepath.Join(root, name)
	// the target must be a directory inside the hosts root exactly —
	// never a symlink escape, never a broader path
	info, err := os.Lstat(target)
	if err != nil {
		return // absent is already-retired truth
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if err := os.RemoveAll(target); err != nil {
		c.log.Warn("retired generation metadata deletion failed", "generation", generation, "instance", instance, "err", err)
		return
	}
	c.jlog("generation_metadata_retired generation=%s instance=%s", generation, instance)
}

// readRuntimeRecord re-reads one generation's host-written identity —
// disconnect evidence carry-forward and validation both need the durable
// process facts rather than control's memory of them.
func (c *Control) readRuntimeRecord(generation, instance string) *runtimeRecord {
	buf, err := os.ReadFile(filepath.Join(c.cfg.StateDir, "hosts", generation+"-"+instance, hostRuntimeFile))
	if err != nil {
		return nil
	}
	var rr runtimeRecord
	if err := json.Unmarshal(buf, &rr); err != nil {
		return nil
	}
	return &rr
}

// validateAdoptionEvidence resolves adopting evidence against live
// process truth — a channel incarnation is exactly where reconciliation
// precision matters, because central maps generation states into session
// truth. A validated-dead process is crash evidence and its durable
// tombstones scan into reconciliation; a live process simply retains its
// adopting expectation. Runs once per channel incarnation, never in the
// inventory assembly path itself.
func (c *Control) validateAdoptionEvidence() {
	for _, ev := range c.evidenceSnapshot() {
		if ev.State != "adopting" || ev.PID == 0 {
			continue
		}
		// a same-key reconnection may already be live — never degrade
		// what the connected truth superseded
		c.hostMu.Lock()
		_, connected := c.hosts[genKey(ev.Generation, ev.Instance)]
		c.hostMu.Unlock()
		if connected {
			continue
		}
		if processLive(ev.PID) {
			continue
		}
		ev.State = "dead_crashed"
		c.noteEvidence(ev)
		c.scanRetiredTombstones(filepath.Join(c.cfg.StateDir, "hosts", ev.Generation+"-"+ev.Instance), ev.Generation, ev.Instance)
		c.jlog("generation_dead_crashed generation=%s instance=%s", ev.Generation, ev.Instance)
		c.log.Warn("adopting generation validated dead — crash evidence",
			"generation", ev.Generation, "instance", ev.Instance)
	}
}
