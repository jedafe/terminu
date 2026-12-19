// The node's machine client: enrollment exchange, channel connect with
// the proof-of-possession handshake, ordered frame I/O, and reconnect
// backoff. There is no bearer token anywhere — every channel proves
// possession of the node private key.
package nclient

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/jedafe/terminu/internal/node/binding"
	"github.com/jedafe/terminu/internal/node/enroll"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// Client carries the node's identity and trust material.
type Client struct {
	Central *binding.Central
	Keys    *binding.Keys
	Build   BuildFacts

	tlsCfg *tls.Config
	http   *http.Client
}

// BuildFacts are node-reported operational metadata.
type BuildFacts struct {
	Version string
	GOOS    string
	GOARCH  string
}

// New constructs the client from the durable binding.
func New(central *binding.Central, keys *binding.Keys, build BuildFacts) (*Client, error) {
	cfg, err := tlsConfig(central.CentralURL, enroll.TLSTrust{
		Mode:       central.TLSMode,
		CAPEM:      central.TLSCAPEM,
		SPKISHA256: central.TLSSPKI,
	})
	if err != nil {
		return nil, err
	}
	return &Client{
		Central: central,
		Keys:    keys,
		Build:   build,
		tlsCfg:  cfg,
		http:    &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}},
	}, nil
}

func activeKey(keys *binding.Keys) (ed25519.PrivateKey, error) {
	seed, err := base64.RawURLEncoding.DecodeString(keys.ActiveKey)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("active key material malformed")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// Enroll performs the enrollment exchange against a parsed bundle — the
// staged key signs the exact transcript; timeouts are uncertain completion
// evidence, never proof of rejection.
func Enroll(ctx context.Context, bundle *enroll.Bundle, priv ed25519.PrivateKey, build BuildFacts, timeout time.Duration, capBytes int) (*enroll.Response, error) {
	cfg, err := tlsConfig(bundle.CentralURL, bundle.TLS)
	if err != nil {
		return nil, err
	}
	if capBytes <= 0 {
		capBytes = 64 * 1024
	}
	pub := priv.Public().(ed25519.PublicKey)
	pubB64 := base64.RawURLEncoding.EncodeToString(pub)
	transcript := ncontrol.EnrollTranscript(bundle.EnrollmentID, bundle.NodeID, pubB64, 1)
	sig := ed25519.Sign(priv, transcript)

	req := enroll.Request{
		V:            1,
		EnrollmentID: bundle.EnrollmentID,
		NodeID:       bundle.NodeID,
		Secret:       bundle.Secret,
		PublicKey:    pubB64,
		KeyVersion:   1,
		KeySignature: base64.RawURLEncoding.EncodeToString(sig),
	}
	req.ControlProtocol.Min = ncontrol.ProtoMin
	req.ControlProtocol.Max = ncontrol.ProtoMax
	req.HostProtocol.Min = ncontrol.HostProtoMin
	req.HostProtocol.Max = ncontrol.HostProtoMax
	req.Build.Version = build.Version
	req.Build.GOOS = build.GOOS
	req.Build.GOARCH = build.GOARCH
	req.Host.Hostname = hostname()
	req.Host.OSUser = osUser()
	req.Host.BootID = bootID()

	buf, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	url := strings.TrimSuffix(bundle.CentralURL, "/") + enroll.EnrollPath
	hcli := &http.Client{
		Transport: &http.Transport{TLSClientConfig: cfg},
		Timeout:   timeout,
		// redirects are endpoint misconfiguration or trust migration —
		// never silent authority discovery
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return fmt.Errorf("redirect refused — enrollment endpoint must be exact")
		},
	}
	hreq, err := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(string(buf)))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := hcli.Do(hreq)
	if err != nil {
		return nil, fmt.Errorf("enrollment exchange: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(capBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(body) > capBytes {
		return nil, fmt.Errorf("enrollment response exceeds cap")
	}
	if resp.StatusCode != 200 {
		return nil, &EnrollError{Status: resp.StatusCode, Body: string(body)}
	}
	var out enroll.Response
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("enrollment response malformed: %w", err)
	}
	if out.NodeID != bundle.NodeID {
		return nil, fmt.Errorf("enrollment response node mismatch — endpoint substitution")
	}
	return &out, nil
}

// EnrollError carries the HTTP rejection truth — the operator-facing
// surface renders central's error envelope honestly.
type EnrollError struct {
	Status int
	Body   string
}

func (e *EnrollError) Error() string {
	return fmt.Sprintf("enrollment rejected (status %d): %s", e.Status, e.Body)
}

// Channel is one live machine connection.
type Channel struct {
	WS               *websocket.Conn
	ConnID           string
	Nonce            string
	Build            BuildFacts
	SelectedProtocol int
	keyVersion       int
	// ReadyKeyVersion is central's current-version report from the ready
	// frame — the rotation state machine's promotion-confirmation evidence
	ReadyKeyVersion int
	priv            ed25519.PrivateKey
	nodeID          string
	bootID          string
	inst            string
}

func hex32() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return hex.EncodeToString(buf)
}

// Connect dials the control channel and performs the proof-of-possession
// handshake — hello, challenge, auth_response, ready.
func (c *Client) Connect(ctx context.Context, instance, handshakeTimeout time.Duration) (*Channel, error) {
	priv, err := activeKey(c.Keys)
	if err != nil {
		return nil, err
	}
	url := strings.TrimSuffix(c.Central.CentralURL, "/") + c.Central.ControlPath
	url = "wss" + strings.TrimPrefix(url, "https")
	dialCtx, cancel := context.WithTimeout(ctx, instance)
	defer cancel()
	ws, _, err := websocket.Dial(dialCtx, url, &websocket.DialOptions{
		HTTPClient:      c.http,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return nil, fmt.Errorf("channel dial: %w", err)
	}

	ch := &Channel{
		WS: ws, ConnID: hex32(), Nonce: hex32(), Build: c.Build,
		keyVersion: c.Keys.ActiveVersion, priv: priv,
		nodeID: c.Central.NodeID, bootID: bootID(), inst: instance2id(),
	}
	if err := ch.handshake(ctx, handshakeTimeout); err != nil {
		ws.Close(websocket.StatusInternalError, "handshake failed")
		return nil, err
	}
	return ch, nil
}

func instance2id() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return "ni_" + hex.EncodeToString(buf)
}

func (ch *Channel) handshake(ctx context.Context, timeout time.Duration) error {
	write := func(frame any) error {
		buf, err := ncontrol.EncodeControl(frame)
		if err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return ch.WS.Write(wctx, websocket.MessageText, buf)
	}
	read := func() (any, error) {
		rctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		mt, data, err := ch.WS.Read(rctx)
		if err != nil {
			return nil, err
		}
		if mt != websocket.MessageText {
			return nil, fmt.Errorf("handshake expects text frames")
		}
		return ncontrol.DecodeControl(data)
	}

	if err := write(&ncontrol.Hello{
		Envelope:        ncontrol.Envelope{V: 1, Type: ncontrol.THello},
		NodeID:          ch.nodeID,
		ControlProtocol: ncontrol.ProtoRange{Min: ncontrol.ProtoMin, Max: ncontrol.ProtoMax},
		HostProtocol:    ncontrol.ProtoRange{Min: ncontrol.HostProtoMin, Max: ncontrol.HostProtoMax},
		Build:           ncontrol.Build{Version: ch.Build.Version, GOOS: ch.Build.GOOS, GOARCH: ch.Build.GOARCH},
		KeyVersion:      ch.keyVersion,
		ConnID:          ch.ConnID,
		BootID:          ch.bootID,
		Instance:        ch.inst,
		NodeNonce:       ch.Nonce,
	}); err != nil {
		return err
	}
	frame, err := read()
	if err != nil {
		return fmt.Errorf("challenge read: %w", err)
	}
	challenge, ok := frame.(*ncontrol.Challenge)
	if !ok {
		if e, isErr := frame.(*ncontrol.Error); isErr {
			return fmt.Errorf("central refused handshake: %s", e.Code)
		}
		return fmt.Errorf("expected challenge, got %T", frame)
	}
	// maximum-overlap selection, computed independently
	overlap := min2(challenge.ControlProtocol.Max, ncontrol.ProtoMax)
	floor := max2(challenge.ControlProtocol.Min, ncontrol.ProtoMin)
	if overlap < floor {
		return fmt.Errorf("no control protocol overlap with central")
	}
	transcript := ncontrol.AuthTranscript(ch.nodeID, ch.ConnID, ch.Nonce,
		challenge.CentralNonce, overlap, ch.keyVersion)
	sig := ed25519.Sign(ch.priv, transcript)
	if err := write(&ncontrol.AuthResponse{
		Envelope:         ncontrol.Envelope{V: 1, Type: ncontrol.TAuthResponse},
		SelectedProtocol: overlap,
		Signature:        base64.RawURLEncoding.EncodeToString(sig),
	}); err != nil {
		return err
	}
	frame, err = read()
	if err != nil {
		return fmt.Errorf("ready read: %w", err)
	}
	ready, ok := frame.(*ncontrol.Ready)
	if !ok {
		if e, isErr := frame.(*ncontrol.Error); isErr {
			return &ChannelRefused{Class: e.Code, Message: e.Message}
		}
		return fmt.Errorf("expected ready, got %T", frame)
	}
	if ready.SelectedProtocol != overlap {
		return fmt.Errorf("central selected protocol %d, want maximum overlap %d", ready.SelectedProtocol, overlap)
	}
	ch.ReadyKeyVersion = ready.KeyVersion
	ch.SelectedProtocol = ready.SelectedProtocol
	return nil
}

// ChannelRefused is a central-side registered close class — node_revoked
// is terminal trust evidence, not a retry loop.
type ChannelRefused struct {
	Class   string
	Message string
}

func (e *ChannelRefused) Error() string {
	return fmt.Sprintf("channel refused: %s — %s", e.Class, e.Message)
}

func min2(a, b int) int {
	if a < b {
		return a
	}
	return b
}
func max2(a, b int) int {
	if a > b {
		return a
	}
	return b
}
