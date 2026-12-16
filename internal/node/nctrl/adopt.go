// Host adoption: accept rendezvous connections, verify peer credentials,
// validate generation/instance truth, complete host_ready, and assemble
// the one logical inventory before any runtime truth flows.
package nctrl

import (
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/jedafe/terminu/internal/node/hcontrol"
	"golang.org/x/sys/unix"
)

// acceptLoop owns one instance's rendezvous listener — every connection
// is peer-credential checked before any frame is read.
func (c *Control) acceptLoop(l net.Listener) {
	for {
		raw, err := l.Accept()
		if err != nil {
			select {
			case <-c.done:
				return
			default:
				c.log.Warn("rendezvous accept", "err", err)
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}
		go c.adoptOne(raw)
	}
}

// adoptOne runs the host-side handshake server half. A host connecting
// with the wrong generation/instance is contradiction evidence — it is
// never silently adopted under whatever identity it claims.
func (c *Control) adoptOne(conn net.Conn) {
	defer conn.Close()
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return
	}
	if err := checkPeerCred(uc); err != nil {
		c.log.Warn("rendezvous peer rejected", "err", err)
		return
	}
	hc := hcontrol.NewConn(uc, c.cfg.MaxFrameBytes())
	uc.SetDeadline(time.Now().Add(time.Duration(c.cfg.HandshakeTimeoutS) * time.Second))

	class, payload, err := hc.ReadFrame()
	if err != nil || class != hcontrol.ClassControl {
		return
	}
	frame, err := hcontrol.DecodeControl(payload)
	if err != nil {
		return
	}
	hello, ok := frame.(*hcontrol.HostHello)
	if !ok {
		return
	}
	// generation/instance must match a registered adoption expectation —
	// launched instances register at launch, survivors at startup scan.
	// Anything else is contradiction evidence, never silent adoption.
	key := genKey(hello.Generation, hello.Instance)
	c.genEvMu.Lock()
	ev, known := c.genEv[key]
	c.genEvMu.Unlock()
	c.hostMu.Lock()
	_, connected := c.hosts[key]
	c.hostMu.Unlock()
	if !known && !connected {
		c.log.Warn("host generation/instance unknown — refusing adoption",
			"got", hello.Generation+"/"+hello.Instance)
		return
	}
	// death evidence is terminal: central may already have errored the
	// generation's sessions on it, and resurrection would contradict
	// reported truth. Timeout-unmanaged differs — nothing was concluded
	// about the sessions, so a clean validated handshake may re-adopt.
	if known && (ev.State == "dead_crashed" || ev.State == "dead_on_older_boot") {
		c.log.Warn("dead-evidenced generation attempted re-adoption — refused, never resurrected",
			"generation", hello.Generation, "instance", hello.Instance)
		return
	}
	if hello.BootID != c.bootID {
		c.log.Warn("host boot mismatch — cross-boot adoption is impossible truth",
			"instance", hello.Instance)
		return
	}
	overlap := hcontrol.ProtoMax // maximum-overlap; v1 overlaps trivially
	if hello.ProtoMax < hcontrol.ProtoMin || hello.ProtoMin > hcontrol.ProtoMax {
		c.log.Warn("host protocol incompatible")
		return
	}
	if err := writeHostControl(hc, &hcontrol.HostReady{
		Envelope:        hcontrol.Envelope{V: 1, Type: hcontrol.THostReady},
		Protocol:        overlap,
		ControlBuild:    version(),
		ControlProtoMin: hcontrol.ProtoMin,
		ControlProtoMax: hcontrol.ProtoMax,
	}); err != nil {
		return
	}
	uc.SetDeadline(time.Time{})

	// assemble exactly one logical inventory before publishing the host
	inv, err := c.readInventory(hc)
	if err != nil {
		c.log.Warn("host inventory failed", "err", err)
		return
	}
	host := &hostConn{
		conn:       hc,
		generation: hello.Generation,
		instance:   hello.Instance,
		inventory:  inv,
		sessions:   map[string]*hcontrol.InventorySession{},
		exits:      map[string]*hcontrol.Exit{},
	}
	for i := range inv.Sessions {
		s := inv.Sessions[i]
		host.sessions[s.SessionID] = &s
	}
	c.hostMu.Lock()
	if prior, ok := c.hosts[key]; ok {
		prior.conn.Close() // a fresh validated connection replaces the stale one
	}
	c.hosts[key] = host
	c.hostMu.Unlock()
	// spawn-in-flight entries pointing at the prior connection resolve
	// here: sessions the fresh inventory proves live route through the
	// live picture; anything else faced a broken dispatch boundary whose
	// truth central reconciles through inventory evidence — never a
	// stale pointer routing into a dead connection
	c.pendingMu.Lock()
	for sid, h := range c.pendingSpawns {
		if h.generation == host.generation && h.instance == host.instance {
			delete(c.pendingSpawns, sid)
		}
	}
	c.pendingMu.Unlock()
	// adoption replaces evidence with the stronger connected truth; a
	// non-current generation immediately enters the drain lifecycle —
	// managed for existing sessions, never a spawn target again
	c.dropEvidence(hello.Generation, hello.Instance)
	if hello.Generation != c.generation {
		c.retireAdoptedHost(host)
	}
	c.jlog("host_adopted generation=%s instance=%s sessions=%d", hello.Generation, hello.Instance, len(inv.Sessions))
	c.log.Info("host adopted", "generation", hello.Generation, "instance", hello.Instance,
		"sessions", len(inv.Sessions), "tombstones", len(inv.Tombstones))

	c.hostReadLoop(host)
}

// readInventory assembles the host's logical inventory with strict
// part/last ordering — nothing may interleave before the final part.
func (c *Control) readInventory(hc *hcontrol.Conn) (*hcontrol.HostInventory, error) {
	merged := &hcontrol.HostInventory{}
	wantPart := 0
	totalBytes := 0
	for {
		class, payload, err := hc.ReadFrame()
		if err != nil {
			return nil, err
		}
		if class != hcontrol.ClassControl {
			return nil, errors.New("binary frame raced ahead of inventory final part")
		}
		frame, err := hcontrol.DecodeControl(payload)
		if err != nil {
			return nil, err
		}
		inv, ok := frame.(*hcontrol.HostInventory)
		if !ok {
			return nil, fmt.Errorf("frame raced ahead of inventory: %T", frame)
		}
		if inv.Part != wantPart {
			return nil, fmt.Errorf("inventory part %d out of order (want %d)", inv.Part, wantPart)
		}
		totalBytes += len(payload)
		if totalBytes > c.cfg.InventoryMaxKB*1024 {
			return nil, errors.New("host inventory exceeds cap")
		}
		merged.Sessions = append(merged.Sessions, inv.Sessions...)
		merged.Tombstones = append(merged.Tombstones, inv.Tombstones...)
		merged.FailedSpawns = append(merged.FailedSpawns, inv.FailedSpawns...)
		if inv.Part == 0 {
			merged.Generation = inv.Generation
			merged.Instance = inv.Instance
			merged.BootID = inv.BootID
			merged.Build = inv.Build
			merged.ProtoMin = inv.ProtoMin
			merged.ProtoMax = inv.ProtoMax
			merged.Retiring = inv.Retiring
		}
		merged.TombstoneOverflow = merged.TombstoneOverflow || inv.TombstoneOverflow
		merged.InputFinalOverflow = merged.InputFinalOverflow || inv.InputFinalOverflow
		merged.MetadataLoss = merged.MetadataLoss || inv.MetadataLoss
		wantPart++
		if inv.Last {
			return merged, nil
		}
	}
}

// hostReadLoop steadies the adopted host connection — runtime truth
// routes into the relay for the machine channel. Connection loss while
// control lives is a transport boundary, not host death: the host keeps
// its PTYs and redials this same rendezvous, so the instance re-enters
// adopting evidence rather than degrading to unmanaged.
func (c *Control) hostReadLoop(host *hostConn) {
	for {
		class, payload, err := host.conn.ReadFrame()
		if err != nil {
			c.log.Info("host connection ended", "err", err, "instance", host.instance)
			key := genKey(host.generation, host.instance)
			c.hostMu.Lock()
			if c.hosts[key] == host {
				delete(c.hosts, key)
			}
			c.hostMu.Unlock()
			// a retiring host whose drain completed exits by design — its
			// terminal report is retiring-with-zero-sessions, which central
			// acknowledgment then retires. Any other disconnection is a
			// transport boundary: the host redials this same rendezvous,
			// so the instance re-enters adopting evidence meanwhile.
			state := "adopting"
			host.mu.Lock()
			remaining := len(host.sessions)
			host.mu.Unlock()
			if host.retiring && remaining == 0 {
				state = hcontrol.LifecycleRetiring
				c.jlog("generation_retired generation=%s instance=%s", host.generation, host.instance)
			}
			ev := &genEvidence{
				Generation: host.generation, Instance: host.instance,
				State: state, BootID: c.bootID,
			}
			// carry forward the durable process identity where it still
			// reads — dead-process validation at channel reconciliation
			// depends on it, and the file is the host's own proof
			if rr := c.readRuntimeRecord(host.generation, host.instance); rr != nil {
				ev.PID = rr.PID
				ev.Build = rr.Build
				ev.ProtoMin = rr.ProtoMin
				ev.ProtoMax = rr.ProtoMax
				ev.Rendezvous = rr.Rendezvous
			}
			c.noteEvidence(ev)
			return
		}
		if class == hcontrol.ClassControl {
			frame, err := hcontrol.DecodeControl(payload)
			if err != nil {
				c.log.Warn("host frame malformed", "err", err)
				continue
			}
			c.hostControlFrame(host, frame)
		} else {
			c.hostBinaryFrame(host, class, payload)
		}
	}
}

// checkPeerCred enforces same-UID-only peers — root included is rejected.
func checkPeerCred(conn *net.UnixConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if credErr != nil {
		return credErr
	}
	if cred.Uid != uint32(unix.Getuid()) {
		return fmt.Errorf("peer uid %d rejected — only the node user may connect", cred.Uid)
	}
	return nil
}

// writeHostControl serializes one control frame onto the host IPC.
func writeHostControl(hc *hcontrol.Conn, frame any) error {
	buf, err := hcontrol.EncodeControl(frame)
	if err != nil {
		return err
	}
	return hc.WriteFrame(hcontrol.ClassControl, buf)
}
