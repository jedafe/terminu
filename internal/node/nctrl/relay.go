// The relay translations: machine truth ↔ host IPC truth. Control never
// invents state between the planes — every frame either forwards,
// translates envelope shape, or is a registered local decision.
package nctrl

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/node/hcontrol"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// --- central→node machine frames → control→host IPC translations ---

func (c *Control) machineControlFrame(ctx context.Context, mconn *mc, frame any) {
	switch f := frame.(type) {
	case *ncontrol.InventoryAck:
		// central incorporated the evidence durably — input_final acks
		// forward to the host; tombstone/generation acknowledgment means
		// control filters them from future inventories (host-side
		// retention stays bounded by its own caps)
		c.applyInventoryAck(f)
	case *ncontrol.Spawn:
		c.noteScanPolicy(f.SessionID, f.Detection.ScanBottomRows)
		c.forwardToHost(&hcontrol.Spawn{
			Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.TSpawn},
			OpID:       f.OpID,
			SessionID:  f.SessionID,
			Cols:       f.Cols,
			Rows:       f.Rows,
			Cwd:        f.Cwd,
			Shell:      f.Shell,
			Argv:       f.Argv,
			Env:        f.Env,
			BoundTool:  f.BoundTool,
			InputEpoch: f.InputEpoch,
			Output: hcontrol.SpawnOutput{
				Cursor:    f.Output.Cursor,
				GrantUpto: f.Output.GrantUpto,
				BufferKB:  f.Output.BufferKB,
			},
			Detection: hcontrol.SpawnDetection{
				QuiescenceMS:   f.Detection.QuiescenceMS,
				ScanBottomRows: f.Detection.ScanBottomRows,
			},
		}, f.SessionID)
	case *ncontrol.Terminate:
		c.forwardToHost(&hcontrol.Terminate{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TTerminate},
			OpID:      f.OpID,
			SessionID: f.SessionID,
		}, f.SessionID)
	case *ncontrol.Resize:
		c.forwardToHost(&hcontrol.Resize{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TResize},
			SessionID: f.SessionID,
			Cols:      f.Cols,
			Rows:      f.Rows,
		}, f.SessionID)
	case *ncontrol.StreamResume:
		// the atomic boundary translation: stream_resume carries output
		// cursor/grant/snapshot intent; input_reset carries the epoch —
		// paired, per the registered IPC contract
		cursor := uint64(0)
		coldResume := f.Cursor == nil
		if !coldResume {
			cursor = *f.Cursor
		}
		c.forwardToHost(&hcontrol.StreamResume{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TStreamResume},
			SessionID: f.SessionID,
			Cursor:    cursor,
			GrantUpto: f.GrantUpto,
			Snapshot:  f.Snapshot,
		}, f.SessionID)
		mconnID := ""
		if mconn != nil {
			mconnID = mconn.ch.ConnID
		}
		c.forwardToHost(&hcontrol.InputReset{
			Envelope:   hcontrol.Envelope{V: 1, Type: hcontrol.TInputReset},
			SessionID:  f.SessionID,
			InputEpoch: f.InputEpoch,
			ConnID:     mconnID,
		}, f.SessionID)
		if coldResume {
			// cold central start: the host needs the snapshot intent —
			// already carried in stream_resume.snapshot above
			c.log.Debug("cold central resume", "session", f.SessionID)
		}
	case *ncontrol.StreamClose:
		c.forwardToHost(&hcontrol.StreamClose{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TStreamClose},
			SessionID: f.SessionID,
		}, f.SessionID)
	case *ncontrol.OutputGrant:
		c.forwardToHost(&hcontrol.OutputGrant{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TOutputGrant},
			SessionID: f.SessionID,
			GrantUpto: f.GrantUpto,
		}, f.SessionID)
	case *ncontrol.InputFinalAck:
		c.forwardToHost(&hcontrol.InputFinalAck{
			Envelope:     hcontrol.Envelope{V: 1, Type: hcontrol.TInputFinalAck},
			SessionID:    f.SessionID,
			ThroughEpoch: f.ThroughEpoch,
		}, f.SessionID)
	case *ncontrol.ScanRequest:
		c.forwardToHost(&hcontrol.ScanRequest{
			Envelope:  hcontrol.Envelope{V: 1, Type: hcontrol.TScanRequest},
			SessionID: f.SessionID,
			Reason:    f.Reason,
		}, f.SessionID)
	case *ncontrol.RotateKey, *ncontrol.RotateKeyCommit, *ncontrol.RotateKeyAbort:
		// rotation state machine — corpus scope decision pending; frames
		// are vocabulary-complete but the node-side machinery is not yet
		// active. Central in initial 7.05 never sends them.
	case *ncontrol.ProbePermit:
		c.onProbePermit(f)
	case *ncontrol.ProbeDeny:
		c.onProbeDeny(f)
	case *ncontrol.Error:
		c.log.Warn("central error frame", "code", f.Code, "session", f.SessionID, "op", f.OpID, "message", f.Message)
	}
}

// machineBinaryFrame forwards central input — the only central→node
// binary type — toward the owning host unchanged.
func (c *Control) machineBinaryFrame(ctx context.Context, hdr *ncontrol.BinaryHeader, payload []byte) {
	if hdr.Type != ncontrol.BInput {
		c.log.Warn("unexpected central binary type", "type", hdr.Type)
		return
	}
	host := c.liveHost()
	if host == nil {
		return // no owner — bytes drop honestly; central sees no ack
	}
	host.writeBinary(&hcontrol.BinaryHeader{
		V:         1,
		Type:      hcontrol.BInput,
		SessionID: hdr.SessionID,
		Seq:       hdr.Seq,
		Epoch:     hdr.Epoch,
	}, payload)
}

// forwardToHost writes one control frame to the live host — a missing
// host means the instruction cannot apply; central reconciles through
// inventory/spawn truth rather than receiving invented success.
func (c *Control) forwardToHost(frame any, sessionID string) {
	host := c.liveHost()
	if host == nil {
		c.log.Warn("no live host for central intent", "session", sessionID)
		return
	}
	host.writeControl(frame)
}

func (c *Control) liveHost() *hostConn {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	return c.hostConn
}

func (h *hostConn) writeControl(frame any) {
	buf, err := hcontrol.EncodeControl(frame)
	if err != nil {
		return
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_ = h.conn.WriteFrame(hcontrol.ClassControl, buf)
}

func (h *hostConn) writeBinary(hdr *hcontrol.BinaryHeader, payload []byte) {
	buf, err := hcontrol.EncodeBinary(hdr, payload)
	if err != nil {
		return
	}
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	_ = h.conn.WriteFrame(hcontrol.ClassBinary, buf)
}

// applyInventoryAck filters durable-acked evidence out of future
// inventories and forwards per-session input final acknowledgments.
func (c *Control) applyInventoryAck(ack *ncontrol.InventoryAck) {
	host := c.liveHost()
	tombAcked := map[string]bool{}
	for _, sid := range ack.TombstonesAcked {
		tombAcked[sid] = true
	}
	c.ackedMu.Lock()
	for sid := range tombAcked {
		c.ackedTombstones[sid] = true
	}
	c.ackedMu.Unlock()
	for _, entry := range ack.InputFinalAcked {
		if host != nil {
			host.writeControl(&hcontrol.InputFinalAck{
				Envelope:     hcontrol.Envelope{V: 1, Type: hcontrol.TInputFinalAck},
				SessionID:    entry.SessionID,
				ThroughEpoch: entry.ThroughEpoch,
			})
		}
	}
}

// --- host→control IPC frames → node→central machine translations ---

func (c *Control) hostControlFrame(host *hostConn, frame any) {
	switch f := frame.(type) {
	case *hcontrol.SpawnResult:
		host.noteSpawned(f)
		c.emitMachine(&ncontrol.SpawnResult{
			Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TSpawnResult},
			OpID:       f.OpID,
			SessionID:  f.SessionID,
			Generation: f.Generation,
			Instance:   f.Instance,
			Outcome:    f.Outcome,
			ErrorClass: strPtrOrNil(f.ErrorClass),
		})
	case *hcontrol.Exit:
		host.noteExited(f)
		// detection truth is session-lifetime — evaluated state never
		// survives the session it describes
		c.dropDetection(f.SessionID)
		c.emitMachine(&ncontrol.Exit{
			Envelope:    ncontrol.Envelope{V: 1, Type: ncontrol.TExit},
			SessionID:   f.SessionID,
			Generation:  host.generation,
			Instance:    host.instance,
			Outcome:     f.Outcome,
			CodePresent: f.CodePresent,
			Code:        f.Code,
			ExitedAt:    msToRFC3339(f.ExitTimeMS),
			BaseSeq:     f.BaseSeq,
			NextSeq:     f.NextSeq,
		})
	case *hcontrol.StreamState:
		host.noteStreamState(f)
		c.emitMachine(&ncontrol.StreamState{
			Envelope:                 ncontrol.Envelope{V: 1, Type: ncontrol.TStreamState},
			SessionID:                f.SessionID,
			Generation:               f.Generation,
			Instance:                 f.Instance,
			Cols:                     f.Cols,
			Rows:                     f.Rows,
			BaseSeq:                  f.BaseSeq,
			NextSeq:                  f.NextSeq,
			InputEpoch:               f.InputEpoch,
			InputSeen:                f.InputSeen,
			InputApplied:             f.InputApplied,
			InputFinal:               translateFinals(f.InputFinal),
			InputFinalEvictedThrough: f.InputFinalEvictedThrough,
			SnapshotID:               strPtrOrNil(f.SnapshotID),
			SnapshotErr:              strPtrOrNil(f.SnapshotErr),
		})
	case *hcontrol.StreamLoss:
		c.emitMachine(&ncontrol.StreamLoss{
			Envelope:    ncontrol.Envelope{V: 1, Type: ncontrol.TStreamLoss},
			SessionID:   f.SessionID,
			LostFrom:    f.LostFrom,
			LostTo:      f.LostTo,
			BaseSeq:     f.BaseSeq,
			NextSeq:     f.NextSeq,
			RepairSeq:   f.RepairSeq,
			SnapshotID:  strPtrOrNil(f.SnapshotID),
			SnapshotErr: strPtrOrNil(f.SnapshotErr),
		})
	case *hcontrol.InputAck:
		c.emitMachine(&ncontrol.InputAck{
			Envelope:   ncontrol.Envelope{V: 1, Type: ncontrol.TInputAck},
			SessionID:  f.SessionID,
			Epoch:      f.Epoch,
			AppliedSeq: f.Applied,
		})
	case *hcontrol.HostStatus:
		c.emitMachine(&ncontrol.HostStatus{
			Envelope:     ncontrol.Envelope{V: 1, Type: ncontrol.THostStatus},
			Generation:   host.generation,
			Instance:     host.instance,
			Lifecycle:    f.Lifecycle,
			LiveSessions: f.LiveSessions,
			Reason:       f.Reason,
			TimeMS:       time.Now().UnixMilli(),
		})
	case *hcontrol.Error:
		c.emitMachine(&ncontrol.Error{
			Envelope:  ncontrol.Envelope{V: 1, Type: ncontrol.TError},
			Code:      f.Code,
			Message:   f.Message,
			SessionID: f.SessionID,
		})
	case *hcontrol.GateEvent:
		// node-local detection input — the correlated snapshot follows
		// as the next same-session binary frame
		c.onGateEvent(f)
	default:
	}
}

// hostBinaryFrame forwards host output/snapshot bytes — output passes
// through; snapshots pass only with repair purpose because detection
// snapshots are node-local evaluation input, never central repair data.
func (c *Control) hostBinaryFrame(host *hostConn, class int, payload []byte) {
	hdr, body, err := hcontrol.DecodeBinary(payload)
	if err != nil {
		c.log.Warn("host binary malformed", "err", err)
		return
	}
	switch hdr.Type {
	case hcontrol.BOutput:
		c.emitMachineBinary(&ncontrol.BinaryHeader{
			V:         1,
			Type:      ncontrol.BOutput,
			SessionID: hdr.SessionID,
			Seq:       hdr.Seq,
		}, body)
	case hcontrol.BSnapshot:
		if hdr.Purpose == hcontrol.PurposeDetection {
			c.onDetectionSnapshot(hdr, body)
			return
		}
		if hdr.Purpose != hcontrol.PurposeRepair {
			return // unknown purposes stop here — never central repair data
		}
		c.emitMachineBinary(&ncontrol.BinaryHeader{
			V:          1,
			Type:       ncontrol.BSnapshot,
			SessionID:  hdr.SessionID,
			Seq:        hdr.Seq,
			SnapshotID: hdr.SnapshotID,
			Purpose:    hdr.Purpose,
			Encoding:   hdr.Encoding,
		}, body)
	}
}

// emitMachine writes one control frame toward central — while the channel
// is down the truth is not lost: inventory re-reconciliation on the next
// incarnation carries positions/evidence forward, and per-session latest
// detection state coalesces rather than queueing unboundedly.
func (c *Control) emitMachine(frame any) {
	c.mcMu.Lock()
	mconn := c.mconn
	c.mcMu.Unlock()
	if mconn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mconn.writeControl(ctx, frame); err != nil {
		c.log.Debug("machine write failed", "err", err)
	}
}

func (c *Control) emitMachineBinary(hdr *ncontrol.BinaryHeader, payload []byte) {
	c.mcMu.Lock()
	mconn := c.mconn
	c.mcMu.Unlock()
	if mconn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := mconn.writeBinary(ctx, hdr, payload); err != nil {
		c.log.Debug("machine binary write failed", "err", err)
	}
}

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func msToRFC3339(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func translateFinals(in []hcontrol.InputFinal) []ncontrol.InputFinal {
	out := make([]ncontrol.InputFinal, len(in))
	for i, f := range in {
		out[i] = ncontrol.InputFinal{Epoch: f.Epoch, Seen: f.Seen, Applied: f.Applied}
	}
	return out
}

// --- machine inventory assembly ---

// sendMachineInventory builds the one logical inventory from the adopted
// host picture — the first post-handshake application message. Evidence
// central already acknowledged is filtered rather than re-reported
// forever.
func (c *Control) sendMachineInventory(ctx context.Context, mconn *mc) error {
	host := c.liveHost()
	inv := &ncontrol.Inventory{
		Envelope:    ncontrol.Envelope{V: 1, Type: ncontrol.TInventory},
		Part:        0,
		Last:        true,
		BootID:      c.bootID,
		InstallMode: detectInstallMode(),
		ControlBuild: ncontrol.Build{
			Version: version(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		},
	}
	if host != nil && host.inventory != nil {
		hi := host.inventory
		liveSessions, liveExits := host.livePicture()
		for _, s := range liveSessions {
			inv.Sessions = append(inv.Sessions, ncontrol.InventorySession{
				SessionID:                s.SessionID,
				Generation:               hi.Generation,
				Instance:                 hi.Instance,
				Cols:                     s.Cols,
				Rows:                     s.Rows,
				BaseSeq:                  s.BaseSeq,
				NextSeq:                  s.NextSeq,
				InputEpoch:               s.InputEpoch,
				InputSeen:                s.InputSeen,
				InputApplied:             s.InputApplied,
				InputFinal:               translateFinals(s.InputFinal),
				InputFinalEvictedThrough: s.InputFinalEvictedThrough,
			})
		}
		c.ackedMu.Lock()
		for _, t := range hi.Tombstones {
			if c.ackedTombstones[t.SessionID] {
				continue
			}
			inv.Tombstones = append(inv.Tombstones, ncontrol.Tombstone{
				SessionID:   t.SessionID,
				Generation:  t.Generation,
				Instance:    t.Instance,
				Outcome:     t.Outcome,
				CodePresent: t.CodePresent,
				Code:        t.Code,
				ExitedAt:    msToRFC3339(t.ExitTimeMS),
				BaseSeq:     t.BaseSeq,
				NextSeq:     t.NextSeq,
			})
		}
		// live-window exits since adoption join the tombstone evidence —
		// central reconciliation needs them exactly once each until acked
		for _, e := range liveExits {
			if c.ackedTombstones[e.SessionID] {
				continue
			}
			inv.Tombstones = append(inv.Tombstones, ncontrol.Tombstone{
				SessionID:   e.SessionID,
				Generation:  hi.Generation,
				Instance:    hi.Instance,
				Outcome:     e.Outcome,
				CodePresent: e.CodePresent,
				Code:        e.Code,
				ExitedAt:    msToRFC3339(e.ExitTimeMS),
				BaseSeq:     e.BaseSeq,
				NextSeq:     e.NextSeq,
			})
		}
		c.ackedMu.Unlock()
		for _, fs := range hi.FailedSpawns {
			inv.SpawnEvidence = append(inv.SpawnEvidence, ncontrol.SpawnEvidence{
				SessionID: fs.SessionID,
				Digest:    fs.Digest,
				State:     "failed_before_ownership",
			})
		}
		lifecycle := hcontrol.LifecycleLive
		if hi.Retiring {
			lifecycle = hcontrol.LifecycleRetiring
		}
		inv.Generations = append(inv.Generations, ncontrol.GenerationState{
			Generation:       hi.Generation,
			Instance:         hi.Instance,
			State:            lifecycle,
			BootID:           hi.BootID,
			Build:            ncontrol.Build{Version: hi.Build},
			HostProtocol:     ncontrol.ProtoRange{Min: hi.ProtoMin, Max: hi.ProtoMax},
			LiveSessions:     len(hi.Sessions),
			MetadataDegraded: hi.MetadataLoss,
		})
		inv.TombstoneOverflow = hi.TombstoneOverflow
		inv.InputFinalOverflow = hi.InputFinalOverflow
		inv.MetadataLoss = hi.MetadataLoss
	} else {
		// no adopted host — explicit degraded lifetime facts, never
		// silence: central reconciles this as host-unavailable evidence
		inv.Generations = append(inv.Generations, ncontrol.GenerationState{
			Generation:   c.generation,
			Instance:     c.instance,
			State:        "adopting",
			BootID:       c.bootID,
			Build:        ncontrol.Build{Version: version()},
			HostProtocol: ncontrol.ProtoRange{Min: hcontrol.ProtoMin, Max: hcontrol.ProtoMax},
		})
		inv.MetadataLoss = true
	}

	buf, err := ncontrol.EncodeControl(inv)
	if err != nil {
		return err
	}
	if len(buf) > c.cfg.InventoryMaxKB*1024 {
		// the sizing invariant: degrade into explicit overflow markers
		// within the cap, never truncate entries silently
		inv.Sessions = nil
		inv.Tombstones = nil
		inv.SpawnEvidence = nil
		inv.TombstoneOverflow = true
		inv.InputFinalOverflow = true
		inv.MetadataLoss = true
		buf, err = ncontrol.EncodeControl(inv)
		if err != nil {
			return err
		}
		if len(buf) > c.cfg.InventoryMaxKB*1024 {
			return fmt.Errorf("degraded inventory still exceeds cap — channel cannot reconcile")
		}
		c.log.Error("inventory degraded to overflow markers — evidence exceeded cap")
	}
	mconn.writeMu.Lock()
	defer mconn.writeMu.Unlock()
	return mconn.ch.WS.Write(ctx, websocket.MessageText, buf)
}
