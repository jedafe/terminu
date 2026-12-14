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

// acceptLoop owns the rendezvous listener — every connection is peer-
// credential checked before any frame is read.
func (c *Control) acceptLoop() {
	for {
		raw, err := c.listener.Accept()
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
	// generation/instance must match what control launched or adopts —
	// a mismatch is contradiction evidence, never silent adoption
	if hello.Generation != c.generation || hello.Instance != c.instance {
		c.log.Warn("host generation/instance mismatch — refusing adoption",
			"want", c.generation+"/"+c.instance, "got", hello.Generation+"/"+hello.Instance)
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
	if c.hostConn != nil {
		c.hostConn.conn.Close() // replaced — one live generation
	}
	c.hostConn = host
	c.hostMu.Unlock()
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
// routes into the relay for the machine channel.
func (c *Control) hostReadLoop(host *hostConn) {
	for {
		class, payload, err := host.conn.ReadFrame()
		if err != nil {
			c.log.Info("host connection ended", "err", err)
			c.hostMu.Lock()
			if c.hostConn == host {
				c.hostConn = nil
			}
			c.hostMu.Unlock()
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
