// Channel steady state: the read loop enforcing inventory-first discipline,
// ordered frame dispatch, and keepalive. Runtime truth may never race
// ahead of the inventory's final part on a new channel.
package nodecentral

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// loop reads frames until close. The first post-handshake logical message
// must be inventory part 0; no runtime frame may interleave before last.
func (ch *channel) loop(ctx context.Context) error {
	keepalive := time.Duration(ch.m.cfg.NodeControlKeepaliveSec) * time.Second
	pongTimeout := keepalive / 2
	if pongTimeout < time.Second {
		pongTimeout = time.Second
	}
	if pongTimeout > 5*time.Second {
		pongTimeout = 5 * time.Second
	}
	pingDone := make(chan struct{})
	defer close(pingDone)
	go ch.pinger(ctx, keepalive, pongTimeout, pingDone)

	for {
		mt, data, err := ch.ws.Read(ctx)
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		if mt == websocket.MessageText {
			if err := ch.controlFrame(ctx, data); err != nil {
				slog.Warn("machine control frame rejected", "node", ch.nodeID, "err", err)
				ch.closeWithReason(reasonProtocol, err.Error())
				return err
			}
			continue
		}
		if mt == websocket.MessageBinary {
			if err := ch.binaryFrame(ctx, data); err != nil {
				ch.closeWithReason(reasonProtocol, err.Error())
				return err
			}
			continue
		}
	}
}

// pinger runs the catalogued keepalive: pings at cadence, and a missed
// pong within the derived timeout is transport loss — data frames never
// substitute.
func (ch *channel) pinger(ctx context.Context, cadence, pongTimeout time.Duration, done chan struct{}) {
	tick := time.NewTicker(cadence)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
			pctx, cancel := context.WithTimeout(ctx, pongTimeout)
			err := ch.ws.Ping(pctx)
			cancel()
			if err != nil {
				ch.closeWithReason(reasonTransport, "pong timeout")
				return
			}
		}
	}
}

// controlFrame enforces inventory-first discipline then dispatches.
func (ch *channel) controlFrame(ctx context.Context, data []byte) error {
	frame, err := ncontrol.DecodeControl(data)
	if err != nil {
		return err
	}
	env := envelopeOf(frame)
	if !ncontrol.IsDirectionValid(env.Type, true) {
		return fmt.Errorf("frame type %q invalid node→central", env.Type)
	}

	ch.invMu.Lock()
	invComplete := ch.invDone
	ch.invMu.Unlock()

	if !invComplete {
		inv, ok := frame.(*ncontrol.Inventory)
		if !ok {
			if env.Type == ncontrol.TError {
				return fmt.Errorf("fatal error before inventory: %s", frame.(*ncontrol.Error).Code)
			}
			return fmt.Errorf("frame %q raced ahead of inventory final part", env.Type)
		}
		return ch.inventoryPart(ctx, inv)
	}

	switch f := frame.(type) {
	case *ncontrol.StreamState:
		return ch.m.streamState(ctx, ch, f)
	case *ncontrol.StreamLoss:
		return ch.m.streamLoss(ctx, ch, f)
	case *ncontrol.InputAck:
		ch.m.inputAck(ch, f)
		return nil
	case *ncontrol.SpawnResult:
		return ch.m.spawnResult(ctx, ch, f)
	case *ncontrol.OpAck:
		return ch.m.opAck(ctx, ch, f)
	case *ncontrol.Exit:
		return ch.m.exitFrame(ctx, ch, f)
	case *ncontrol.HostStatus:
		return ch.m.hostStatus(ctx, ch, f)
	case *ncontrol.Detection:
		ch.m.mu.Lock()
		h := ch.m.detHandler
		ch.m.mu.Unlock()
		if h != nil {
			h(ch.nodeID, f)
		}
		return nil
	case *ncontrol.ProbeRequest:
		return ch.probeRequest(ctx, f)
	case *ncontrol.ProbeResult:
		ch.probeResult(f)
		return nil
	case *ncontrol.ClassifyResult:
		ch.classifyResult(f)
		return nil
	case *ncontrol.RotateKeyResponse:
		return ch.m.handleRotateKeyResponse(ctx, ch, f)
	case *ncontrol.Error:
		// operation-level error frames are evidence, never channel-fatal
		if f.SessionID != "" {
			return ch.m.operationError(ctx, ch, f)
		}
		return fmt.Errorf("channel-fatal error: %s", f.Code)
	case *ncontrol.Inventory:
		return fmt.Errorf("second logical inventory on one channel")
	default:
		return fmt.Errorf("unhandled frame type %q", env.Type)
	}
}

func envelopeOf(frame any) ncontrol.Envelope {
	type env interface {
		GetEnvelope() ncontrol.Envelope
	}
	// Envelope is embedded in every frame — extract via type switch on
	// the small set, avoiding reflection in the hot path.
	switch f := frame.(type) {
	case *ncontrol.Inventory:
		return f.Envelope
	case *ncontrol.StreamState:
		return f.Envelope
	case *ncontrol.Error:
		return f.Envelope
	case *ncontrol.Exit:
		return f.Envelope
	default:
		// single shared layout — JSON roundtrip is off the hot path only
		// for exotic types; use the struct's first fields via marshal
		buf, _ := json.Marshal(frame)
		var e ncontrol.Envelope
		_ = json.Unmarshal(buf, &e)
		return e
	}
}

// inventoryPart assembles the one logical inventory: zero-based contiguous
// parts, cap-bounded, nothing interleaved (enforced by the gate above).
func (ch *channel) inventoryPart(ctx context.Context, inv *ncontrol.Inventory) error {
	ch.invMu.Lock()
	wantPart := len(ch.invParts)
	if inv.Part != wantPart {
		ch.invMu.Unlock()
		return fmt.Errorf("inventory part %d out of order (want %d)", inv.Part, wantPart)
	}
	// bound the reassembly — the inventory cap is a streaming decode limit
	partBytes, _ := ncontrol.EncodeControl(inv)
	ch.invBytes += len(partBytes)
	if ch.invBytes > ch.m.cfg.NodeInventoryMaxKB*1024 {
		ch.invMu.Unlock()
		return fmt.Errorf("inventory exceeds catalogued cap")
	}
	ch.invParts = append(ch.invParts, inv)
	done := inv.Last
	parts := append([]*ncontrol.Inventory(nil), ch.invParts...)
	if done {
		ch.invDone = true
	}
	ch.invMu.Unlock()

	if !done {
		return nil
	}
	// Final part arrived: reconcile durably BEFORE anything else proceeds.
	// Until this commits, session-affecting dispatch is impossible and
	// runtime truth already waited at the gate above.
	if err := ch.m.reconcileInventory(ctx, ch, parts); err != nil {
		return fmt.Errorf("inventory reconciliation: %w", err)
	}
	ch.mu.Lock()
	ch.phase = "reconciled"
	ch.mu.Unlock()
	// rotation recovery resumes only now — the channel is fully
	// authenticated and reconciled, and the durable pending state alone
	// decides which boundary resumption is lawful
	ch.m.resumeRotation(ctx, ch)
	return nil
}

// binaryFrame routes stream payloads. Input never arrives node→central;
// detection-purpose snapshots are rejected on this socket by contract.
func (ch *channel) binaryFrame(ctx context.Context, data []byte) error {
	hdr, payload, err := ncontrol.DecodeBinary(data)
	if err != nil {
		return err
	}
	ch.invMu.Lock()
	invComplete := ch.invDone
	ch.invMu.Unlock()
	if !invComplete {
		return fmt.Errorf("binary frame raced ahead of inventory final part")
	}
	switch hdr.Type {
	case ncontrol.BOutput:
		return ch.m.outputBytes(ch, hdr, payload)
	case ncontrol.BSnapshot:
		if hdr.Purpose == "detection" {
			return fmt.Errorf("detection-purpose snapshot on machine channel — protocol error")
		}
		return ch.m.snapshotBytes(ctx, ch, hdr, payload)
	case ncontrol.BInput:
		return fmt.Errorf("input frame node→central — direction violation")
	default:
		return fmt.Errorf("binary type %q unknown", hdr.Type)
	}
}
