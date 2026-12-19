// One authenticated node-control channel: handshake state machine,
// ordered writer with causal priority, inventory assembly, and the
// per-session reconciliation state central dispatches against.
package nodecentral

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// channelCloseReason is one of the registered channel-fatal classes.
type closeReason string

const (
	reasonReplaced     closeReason = "replaced"
	reasonRevoked      closeReason = "node_revoked"
	reasonUnknownNode  closeReason = "unknown_node"
	reasonStaleKey     closeReason = "stale_key"
	reasonIncompatible closeReason = "incompatible"
	reasonProtocol     closeReason = "protocol_error"
	reasonRateLimited  closeReason = "rate_limited"
	reasonRotation     closeReason = "rotation_reauth"
	reasonTransport    closeReason = "transport_loss"
)

// wsConn is the minimal websocket surface the channel machine needs —
// an interface so integration tests can drive the state machine over
// in-memory pipes.
type wsConn interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
	Write(ctx context.Context, mt websocket.MessageType, data []byte) error
	Close(code websocket.StatusCode, reason string) error
	Ping(ctx context.Context) error
	SetReadLimit(limit int64)
}

// channel is one machine WebSocket's central-side state machine.
type channel struct {
	m      *Manager
	ws     wsConn
	nodeID string

	// handshake-established identity
	connID           string
	instance         string
	bootID           string
	keyVersion       int
	buildVer         string
	selectedProtocol int

	activatedAt time.Time

	// rotationPromoted marks this incarnation as the activation proof —
	// the pending key authenticated post-commit and promoted
	rotationPromoted bool

	// probe licensing — the small volatile permit cache, structurally
	// channel-incarnation scoped: a new channel starts empty, so permits
	// never survive as cross-incarnation execution authority
	probeDecisions map[string]*probeDecision

	// state: handshaking → awaiting inventory → reconciled → closed
	mu         sync.Mutex
	phase      string
	closeOnce  sync.Once
	closed     chan struct{}
	closeClass closeReason

	// write serialization — causal priority control > snapshots > bulk
	// output is a sender-side concern on the node; central→node control
	// always precedes input within this writer.
	wmu sync.Mutex

	// inventory assembly — exactly one logical inventory per channel
	invMu    sync.Mutex
	invParts []*ncontrol.Inventory
	invDone  bool
	invBytes int

	// sessions central dispatched or adopted on this channel — input
	// epochs/cursors live in the mirror objects; this set is what close
	// finalization walks.
	sessMu   sync.Mutex
	sessions map[string]struct{}

	node gen.Node // durable row snapshot taken at handshake
}

func hex32() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

func (ch *channel) reconciled() bool {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.phase == "reconciled"
}

// writeControl serializes one control frame — all central→node control
// ordering flows through the single writer mutex.
func (ch *channel) writeControl(ctx context.Context, frame any) error {
	buf, err := ncontrol.EncodeControl(frame)
	if err != nil {
		return err
	}
	ch.wmu.Lock()
	defer ch.wmu.Unlock()
	return ch.ws.Write(ctx, websocket.MessageText, buf)
}

// writeInput serializes one binary input frame — input never overtakes
// control because both share the writer mutex in issue order.
func (ch *channel) writeInput(ctx context.Context, hdr *ncontrol.BinaryHeader, payload []byte) error {
	buf, err := ncontrol.EncodeBinary(hdr, payload)
	if err != nil {
		return err
	}
	ch.wmu.Lock()
	defer ch.wmu.Unlock()
	return ch.ws.Write(ctx, websocket.MessageBinary, buf)
}

func (ch *channel) closeWithReason(class closeReason, msg string) {
	ch.closeOnce.Do(func() {
		ch.mu.Lock()
		ch.closeClass = class
		ch.mu.Unlock()
		// Best-effort error frame before close — the close itself is not
		// the only signal on this channel either.
		if class != reasonTransport {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = ch.writeControl(ctx, &ncontrol.Error{
				Envelope: ncontrol.Envelope{V: 1, Type: ncontrol.TError},
				Code:     string(class), Message: msg,
			})
			cancel()
		}
		_ = ch.ws.Close(websocket.StatusNormalClosure, string(class))
		close(ch.closed)
	})
}

// serve runs the channel state machine: handshake → inventory → steady.
// It returns when the channel closes for any reason.
func (m *Manager) serve(ctx context.Context, wsconn wsConn, sourceKey string) {
	ch := &channel{
		m: m, ws: wsconn, phase: "handshaking",
		closed:   make(chan struct{}),
		sessions: map[string]struct{}{},
	}
	m.halfOpenBegin(sourceKey)
	// Exactly-once tier exit: the connection is half-open until it
	// authenticates or dies pre-auth, whichever comes first. A plain
	// defer + explicit end would decrement twice — and the deferred fire
	// for an authenticated channel lands when the channel closes, possibly
	// days later, silently erasing whatever handshakes share the source
	// key by then.
	inHalfOpen := true
	leaveHalfOpen := func() {
		if inHalfOpen {
			inHalfOpen = false
			m.halfOpenEnd(sourceKey)
		}
	}
	defer leaveHalfOpen()

	fail := func(class closeReason, msg string) {
		ch.closeWithReason(class, msg)
		if ch.nodeID != "" {
			m.deactivation(ch)
		}
	}

	if err := ch.handshake(ctx); err != nil {
		slog.Warn("node handshake failed", "err", err, "node", ch.nodeID)
		fail(ch.closeClass, err.Error())
		return
	}
	if err := m.activation(ch); err != nil {
		fail(reasonRateLimited, err.Error())
		return
	}
	leaveHalfOpen() // authenticated — leaves the half-open tier
	m.emitEvent("node.connection", map[string]any{
		"node_id": ch.nodeID, "state": "online", "conn_id": ch.connID,
	})

	defer m.deactivation(ch)
	defer m.channelClosedTruth(ch)

	if err := ch.loop(ctx); err != nil {
		slog.Info("node channel closed", "node", ch.nodeID, "err", err)
	}
}

// handshake performs the four-step machine authentication exactly:
// hello → challenge → auth_response → ready, each inside the catalogued
// handshake timeout.
func (ch *channel) handshake(ctx context.Context) error {
	m := ch.m
	timeout := time.Duration(m.cfg.NodeHandshakeTimeoutSec) * time.Second

	read := func() (any, error) {
		rctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		mt, data, err := ch.ws.Read(rctx)
		if err != nil {
			return nil, fmt.Errorf("read: %w", err)
		}
		if mt != websocket.MessageText {
			return nil, fmt.Errorf("handshake expects text frames")
		}
		return ncontrol.DecodeControl(data)
	}

	frame, err := read()
	if err != nil {
		ch.closeClass = reasonProtocol
		return err
	}
	hello, ok := frame.(*ncontrol.Hello)
	if !ok {
		ch.closeClass = reasonProtocol
		return fmt.Errorf("first frame must be hello")
	}
	ch.connID = hello.ConnID
	ch.instance = hello.Instance
	ch.bootID = hello.BootID
	ch.keyVersion = hello.KeyVersion
	ch.buildVer = hello.Build.Version
	ch.nodeID = hello.NodeID

	// Look up the durable node row — unknown/revoked/stale-key are
	// distinct registered close classes.
	node, err := m.q.GetNode(ctx, hello.NodeID)
	if errors.Is(err, sql.ErrNoRows) {
		ch.closeClass = reasonUnknownNode
		return fmt.Errorf("unknown node %s", hello.NodeID)
	}
	if err != nil {
		ch.closeClass = reasonProtocol
		return err
	}
	if node.RevokedAt.Valid {
		ch.closeClass = reasonRevoked
		return fmt.Errorf("node revoked")
	}
	// Key version must be the current key — or exactly the pending
	// rotation key, and only after the durable commit_in_progress mark:
	// before that point a new-key authentication is noncompliant evidence
	// (the node cannot lawfully have activated), never early promotion.
	pendingAuth := false
	if hello.KeyVersion != int(node.KeyVersion) {
		pendingOK := node.PendingKeyVersion.Valid &&
			hello.KeyVersion == int(node.PendingKeyVersion.Int64) &&
			node.PendingPublicKey.Valid &&
			node.PendingKeyState == "commit_in_progress"
		if !pendingOK {
			ch.closeClass = reasonStaleKey
			return fmt.Errorf("stale key version %d (current %d)", hello.KeyVersion, node.KeyVersion)
		}
		pendingAuth = true
	}
	// Protocol overlap must exist before a challenge is even meaningful.
	overlap := min(hello.ControlProtocol.Max, ncontrol.ProtoMax)
	floor := max(hello.ControlProtocol.Min, ncontrol.ProtoMin)
	if overlap < floor {
		ch.closeClass = reasonIncompatible
		return fmt.Errorf("no control protocol overlap")
	}
	ch.node = node

	centralNonce := hex32()
	if err := ch.writeControl(ctx, &ncontrol.Challenge{
		Envelope:     ncontrol.Envelope{V: 1, Type: ncontrol.TChallenge},
		CentralNonce: centralNonce,
		ControlProtocol: ncontrol.ProtoRange{
			Min: ncontrol.ProtoMin, Max: ncontrol.ProtoMax,
		},
		Build: ncontrol.Build{Version: centralVersion()},
	}); err != nil {
		ch.closeClass = reasonTransport
		return err
	}

	frame, err = read()
	if err != nil {
		ch.closeClass = reasonProtocol
		return err
	}
	authResp, ok := frame.(*ncontrol.AuthResponse)
	if !ok {
		ch.closeClass = reasonProtocol
		return fmt.Errorf("expected auth_response")
	}
	// Downgrade discipline: central independently recomputes the maximum
	// overlap; a signed selection below it is a protocol error.
	if authResp.SelectedProtocol != overlap {
		ch.closeClass = reasonIncompatible
		return fmt.Errorf("selected protocol %d below maximum overlap %d — downgrade", authResp.SelectedProtocol, overlap)
	}
	// Verify the transcript signature against the presented key version's
	// stored public key.
	pubB64 := node.PublicKey
	if hello.KeyVersion != int(node.KeyVersion) {
		pubB64 = node.PendingPublicKey.String
	}
	pubRaw, err := base64.RawURLEncoding.DecodeString(pubB64)
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		ch.closeClass = reasonProtocol
		return fmt.Errorf("stored public key undecodable")
	}
	sig, err := base64.RawURLEncoding.DecodeString(authResp.Signature)
	if err != nil {
		ch.closeClass = reasonProtocol
		return fmt.Errorf("signature not base64url")
	}
	transcript := ncontrol.AuthTranscript(hello.NodeID, hello.ConnID,
		hello.NodeNonce, centralNonce, authResp.SelectedProtocol, hello.KeyVersion)
	if !ncontrol.VerifySignature(pubRaw, transcript, sig) {
		ch.closeClass = reasonProtocol
		return fmt.Errorf("auth signature invalid")
	}

	// promotion: authentication with exactly the pending key after the
	// commit point-of-no-return proves the node activated — promote
	// atomically and audit completion. Never early: state-gating above
	// already excluded every other path.
	keyVersion := int(node.KeyVersion)
	if pendingAuth {
		// promotion and its audit commit in one transaction — the same
		// discipline as verification: a privileged security transition
		// never exists without its evidence
		if m.db == nil {
			ch.closeClass = reasonProtocol
			return fmt.Errorf("nodecentral: raw db handle not wired")
		}
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			ch.closeClass = reasonProtocol
			return err
		}
		promoted, err := gen.New(m.db).WithTx(tx).PromoteNodeKey(ctx, node.ID)
		if err != nil || promoted == 0 {
			_ = tx.Rollback()
			ch.closeClass = reasonProtocol
			return fmt.Errorf("rotation promotion commit failed — never claiming completion")
		}
		keyVersion = int(node.PendingKeyVersion.Int64)
		if m.br != nil {
			if err := m.br.AuditTx(ctx, tx, broker.Op{
				Actor:  auth.NodePrincipal(node.ID),
				Action: "node.key_rotate",
				Target: node.ID,
				Risk:   broker.RiskControlled,
				Argv:   []string{"promote", fmt.Sprintf("version=%d", keyVersion)},
			}, "ok"); err != nil {
				_ = tx.Rollback()
				ch.closeClass = reasonProtocol
				return fmt.Errorf("rotation promotion audit: %w — the transition rolls back rather than exist unaudited", err)
			}
		}
		if err := tx.Commit(); err != nil {
			ch.closeClass = reasonProtocol
			return fmt.Errorf("rotation promotion commit: %w", err)
		}
		ch.rotationPromoted = true
	}

	ch.mu.Lock()
	ch.phase = "awaiting_inventory"
	ch.activatedAt = m.now()
	ch.selectedProtocol = overlap
	ch.mu.Unlock()

	return ch.writeControl(ctx, &ncontrol.Ready{
		Envelope:         ncontrol.Envelope{V: 1, Type: ncontrol.TReady},
		SelectedProtocol: overlap,
		CentralTimeMS:    m.now().UnixMilli(),
		Build:            ncontrol.Build{Version: centralVersion()},
		KeyVersion:       keyVersion,
	})
}

var centralVer = "dev"

// SetCentralVersion wires the build version handshake/inventory truth.
func SetCentralVersion(v string) { centralVer = v }
func centralVersion() string     { return centralVer }

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// fingerprint renders the catalogued SHA256 fingerprint form of a raw key.
func fingerprint(pubRaw []byte) string {
	sum := sha256.Sum256(pubRaw)
	return hex.EncodeToString(sum[:])
}
