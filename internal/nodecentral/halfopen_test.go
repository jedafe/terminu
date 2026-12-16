// Ref: .teos/sections/15-remote-node-daemon.md — machine-channel admission.
// Regression: the half-open tier exit is exactly-once. An authenticated
// channel leaves the tier at activation; when it closes days later the
// deferred cleanup must be a no-op — otherwise it silently decrements
// whatever in-flight handshakes share the source key by then, corrupting
// the global half-open DoS cap for the exact multi-node-behind-one-NAT
// deployment the cap exists for.
package nodecentral

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

var errNoChallenge = errors.New("challenge frame never written")

// handshakeWS plays the node side of the four-step machine handshake
// against serve(): hello, then — once the challenge frame is observable
// in the written frames — a correctly signed auth_response, then steady
// state blocked on the context.
type handshakeWS struct {
	mu     sync.Mutex
	frames [][]byte
	reads  int

	nodeID  string
	connID  string
	nonce   string
	keyVer  int
	priv    ed25519.PrivateKey
	overlap int
}

func (h *handshakeWS) Write(ctx context.Context, mt websocket.MessageType, data []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.frames = append(h.frames, append([]byte(nil), data...))
	return nil
}

func (h *handshakeWS) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	h.mu.Lock()
	h.reads++
	n := h.reads
	h.mu.Unlock()

	switch n {
	case 1:
		hello := &ncontrol.Hello{
			Envelope:        ncontrol.Envelope{V: 1, Type: ncontrol.THello},
			NodeID:          h.nodeID,
			ControlProtocol: ncontrol.ProtoRange{Min: 1, Max: 1},
			HostProtocol:    ncontrol.ProtoRange{Min: 1, Max: 1},
			Build:           ncontrol.Build{Version: "test"},
			KeyVersion:      h.keyVer,
			ConnID:          h.connID,
			BootID:          "boot-1",
			Instance:        "inst-1",
			NodeNonce:       h.nonce,
		}
		data, err := ncontrol.EncodeControl(hello)
		if err != nil {
			return 0, nil, err
		}
		return websocket.MessageText, data, nil
	case 2:
		// central must have written the challenge before it reads again —
		// the handshake's lockstep makes this deterministic.
		h.mu.Lock()
		var challenge *ncontrol.Challenge
		for _, raw := range h.frames {
			frame, err := ncontrol.DecodeControl(raw)
			if err != nil {
				continue
			}
			if c, ok := frame.(*ncontrol.Challenge); ok {
				challenge = c
			}
		}
		h.mu.Unlock()
		if challenge == nil {
			return 0, nil, errNoChallenge
		}
		transcript := ncontrol.AuthTranscript(h.nodeID, h.connID, h.nonce,
			challenge.CentralNonce, h.overlap, h.keyVer)
		sig := ed25519.Sign(h.priv, transcript)
		resp := &ncontrol.AuthResponse{
			Envelope:         ncontrol.Envelope{V: 1, Type: ncontrol.TAuthResponse},
			SelectedProtocol: h.overlap,
			Signature:        base64.RawURLEncoding.EncodeToString(sig),
		}
		data, err := ncontrol.EncodeControl(resp)
		if err != nil {
			return 0, nil, err
		}
		return websocket.MessageText, data, nil
	default:
		<-ctx.Done()
		return 0, nil, ctx.Err()
	}
}

func (h *handshakeWS) Close(code websocket.StatusCode, reason string) error { return nil }
func (h *handshakeWS) Ping(ctx context.Context) error                       { return nil }
func (h *handshakeWS) SetReadLimit(limit int64)                             {}

func (h *handshakeWS) sawReady() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, raw := range h.frames {
		var env struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &env); err == nil && env.Type == ncontrol.TReady {
			return true
		}
	}
	return false
}

func halfOpenCount(m *Manager, key string) int {
	m.halfOpenMu.Lock()
	defer m.halfOpenMu.Unlock()
	return m.halfOpen[key]
}

// The exact interleaving the double-decrement corrupts: channel A
// authenticates and leaves the tier; handshake B begins from the same
// source; channel A closes. B's in-flight count must survive A's
// teardown untouched.
func TestHalfOpenExactlyOncePerConnection(t *testing.T) {
	m, _ := testManager(t)
	_, req, priv := mintAndBuildRequest(t, m)
	if _, err := m.ConsumeEnrollment(context.Background(), req); err != nil {
		t.Fatalf("enroll: %v", err)
	}

	const src = "nat-source"
	ws := &handshakeWS{
		nodeID: req.NodeID, connID: "conn-a", nonce: "0123456789abcdef0123456789abcdef",
		keyVer: 1, priv: priv, overlap: 1,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.serve(ctx, ws, src)
		close(done)
	}()

	// The channel authenticates and leaves the half-open tier.
	deadline := time.Now().Add(5 * time.Second)
	for !ws.sawReady() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !ws.sawReady() {
		t.Fatal("handshake never completed — scripted client broken")
	}
	deadline = time.Now().Add(5 * time.Second)
	for halfOpenCount(m, src) != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := halfOpenCount(m, src); n != 0 {
		t.Fatalf("half-open count after authentication = %d, want 0 — authenticated channel must leave the tier", n)
	}

	// A second handshake begins from the same source while A stays open.
	m.halfOpenBegin(src)
	if n := halfOpenCount(m, src); n != 1 {
		t.Fatalf("half-open count after second begin = %d, want 1", n)
	}

	// Channel A closes. Its deferred cleanup must be a no-op — the count
	// belongs to handshake B alone now.
	cancel()
	<-done
	if n := halfOpenCount(m, src); n != 1 {
		t.Fatalf("half-open count after channel close = %d, want 1 — the dead channel's teardown erased handshake B's in-flight slot", n)
	}
}
