// The machine-channel lifecycle: connect with backoff, inventory-first
// discipline, and the central→host half of the relay. Reconnects are
// transport boundaries — input epochs close, relays re-reconcile, and no
// truth invented in between.
package nctrl

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/node/binding"
	"github.com/jedafe/terminu/internal/node/nclient"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// currentKeys reads the live key snapshot under the lock — rotation
// activation replaces it mid-process, and authentication must never use
// a stale copy.
func (c *Control) currentKeys() *binding.Keys {
	c.keysMu.RLock()
	defer c.keysMu.RUnlock()
	return c.keys
}

// machineLoop runs the central connection lifecycle forever — reconnect
// backoff with jitter, never a credential retry storm, never insecure
// fallback.
func (c *Control) machineLoop(ctx context.Context) error {
	initial := time.Duration(c.cfg.ReconnectInitialMS) * time.Millisecond
	maxB := time.Duration(c.cfg.ReconnectMaxS) * time.Second
	backoff := initial
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return nil
		default:
		}
		err := c.serveMachine(ctx)
		if err != nil {
			if errors.Is(err, errRevoked) {
				c.log.Error("node revoked by central — trust ended, not retrying", "err", err)
				c.jlog("central_revoked err=%v", err)
				return err
			}
			c.log.Info("machine channel ended", "err", err)
			c.jlog("central_channel_end err=%v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return nil
		case <-time.After(jitterBackoff(backoff)):
		}
		backoff *= 2
		if backoff > maxB {
			backoff = maxB
		}
	}
}

func jitterBackoff(d time.Duration) time.Duration {
	// ±20% jitter — never a fixed thundering retry
	n := time.Now().UnixNano() % 400
	factor := 0.8 + float64(n)/1000.0
	return time.Duration(float64(d) * factor)
}

var errRevoked = errors.New("node trust revoked")

// mc is the live machine channel state — writes serialize through one
// mutex so control/binary ordering is the issue order.
type mc struct {
	ch      *nclient.Channel
	writeMu sync.Mutex
}

// writeControl emits one machine control frame.
func (m *mc) writeControl(ctx context.Context, frame any) error {
	buf, err := ncontrol.EncodeControl(frame)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.ch.WS.Write(ctx, websocket.MessageText, buf)
}

// writeBinary emits one machine binary frame — same writer mutex, so
// ordering against control frames is causal issue order.
func (m *mc) writeBinary(ctx context.Context, hdr *ncontrol.BinaryHeader, payload []byte) error {
	buf, err := ncontrol.EncodeBinary(hdr, payload)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.ch.WS.Write(ctx, websocket.MessageBinary, buf)
}

// serveMachine runs one machine-channel incarnation: connect, inventory,
// steady relay. Any failure ends the incarnation.
func (c *Control) serveMachine(ctx context.Context) error {
	// keys reload per incarnation — the startup snapshot must not pin a
	// key that rotation activated while the previous channel was live;
	// the durable file is the truth, exactly as crash recovery requires
	if keys, err := c.store.LoadKeys(); err == nil && keys != nil {
		c.keysMu.Lock()
		c.keys = keys
		c.keysMu.Unlock()
	}
	cli, err := nclient.New(c.central, c.currentKeys(), nclient.BuildFacts{
		Version: version(), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
	})
	if err != nil {
		return err
	}
	timeout := time.Duration(c.cfg.HandshakeTimeoutS) * time.Second
	ch, err := cli.Connect(ctx, timeout, timeout)
	if err != nil {
		var refused *nclient.ChannelRefused
		if errors.As(err, &refused) && refused.Class == "node_revoked" {
			return fmt.Errorf("%w: %s", errRevoked, refused.Message)
		}
		return err
	}
	defer ch.WS.Close(websocket.StatusNormalClosure, "incarnation ending")
	ch.WS.SetReadLimit(int64(c.cfg.ControlMaxFrameKB) * 1024)
	c.jlog("central_connected key_version=%d", ch.ReadyKeyVersion)

	// promotion confirmation: central's current-version report is the
	// only evidence that lets the retired key leave the durable file
	c.confirmPromotionIfReady(ch.ReadyKeyVersion)

	mconn := &mc{ch: ch}
	c.mcMu.Lock()
	c.mconn = mconn
	c.mcMu.Unlock()
	defer func() {
		c.mcMu.Lock()
		if c.mconn == mconn {
			c.mconn = nil
		}
		c.mcMu.Unlock()
	}()

	// dead-process validation resolves before assembly — inventory truth
	// must distinguish crash evidence from still-adopting expectation
	c.validateAdoptionEvidence()

	// inventory must be the first post-handshake logical application
	// message — assembled from the adopted host picture
	if err := c.sendMachineInventory(ctx, mconn); err != nil {
		return fmt.Errorf("machine inventory: %w", err)
	}
	c.log.Info("machine channel active", "conn", ch.ConnID)

	// mandatory refresh (§15): after channel reconciliation every live
	// session re-evaluates with trigger reconcile — even unchanged state
	// crosses, so central never trusts pre-partition detection blindly
	c.refreshDetectionAfterReconcile()

	// probe permits are channel-incarnation scoped — in-flight requests
	// retransmit under their identical idempotence key
	c.retransmitProbesAfterReconcile()

	// keepalive — the catalogued cadence, missed pongs are transport loss
	keepDone := make(chan struct{})
	defer close(keepDone)
	go c.machineKeepalive(ctx, mconn, keepDone)

	return c.machineReadLoop(ctx, mconn)
}

// machineKeepalive pings at cadence; data frames never substitute.
func (c *Control) machineKeepalive(ctx context.Context, mconn *mc, done chan struct{}) {
	cadence := time.Duration(c.cfg.ControlKeepaliveS) * time.Second
	pongTimeout := cadence / 2
	if pongTimeout < time.Second {
		pongTimeout = time.Second
	}
	if pongTimeout > 5*time.Second {
		pongTimeout = 5 * time.Second
	}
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
			err := mconn.ch.WS.Ping(pctx)
			cancel()
			if err != nil {
				mconn.ch.WS.Close(websocket.StatusGoingAway, "pong timeout")
				return
			}
		}
	}
}

// machineReadLoop dispatches central intent into the relay.
func (c *Control) machineReadLoop(ctx context.Context, mconn *mc) error {
	for {
		mt, data, err := mconn.ch.WS.Read(ctx)
		if err != nil {
			return err
		}
		if mt == websocket.MessageText {
			frame, err := ncontrol.DecodeControl(data)
			if err != nil {
				return fmt.Errorf("central frame malformed: %w", err)
			}
			if !ncontrol.IsDirectionValid(envelopeType(frame), false) {
				return fmt.Errorf("frame invalid central→node direction")
			}
			c.machineControlFrame(ctx, mconn, frame)
			continue
		}
		if mt == websocket.MessageBinary {
			hdr, payload, err := ncontrol.DecodeBinary(data)
			if err != nil {
				return fmt.Errorf("central binary malformed: %w", err)
			}
			c.machineBinaryFrame(ctx, hdr, payload)
		}
	}
}

func envelopeType(frame any) string {
	switch f := frame.(type) {
	case *ncontrol.Challenge:
		return f.Type
	case *ncontrol.Ready:
		return f.Type
	case *ncontrol.InventoryAck:
		return f.Type
	case *ncontrol.Spawn:
		return f.Type
	case *ncontrol.Terminate:
		return f.Type
	case *ncontrol.Resize:
		return f.Type
	case *ncontrol.StreamResume:
		return f.Type
	case *ncontrol.StreamClose:
		return f.Type
	case *ncontrol.OutputGrant:
		return f.Type
	case *ncontrol.InputFinalAck:
		return f.Type
	case *ncontrol.ScanRequest:
		return f.Type
	case *ncontrol.ClassifyRequest:
		return f.Type
	case *ncontrol.ProbePermit:
		return f.Type
	case *ncontrol.ProbeDeny:
		return f.Type
	case *ncontrol.RotateKey:
		return f.Type
	case *ncontrol.RotateKeyCommit:
		return f.Type
	case *ncontrol.RotateKeyAbort:
		return f.Type
	case *ncontrol.Error:
		return f.Type
	}
	return ""
}
