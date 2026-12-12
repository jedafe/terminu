// Ref: .teos/sections/08-infrastructure-view.md, .teos/adr/ADR-012-ssh-target-transport-model.md
// The SSH transport layer: one multiplexed client connection per profile,
// lazy establishment, explicit host trust, honest state machine. Transport
// death is honest death — this package never reconnects and never respawns;
// it reports the death and stays down until a caller explicitly retries.
package conn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jedafe/terminu/internal/secrets"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// ConnState is the connection state machine from §08:
// disconnected → connecting → connected, failure lands in failed with
// the reason class recorded. Transitions emit through the OnState hook —
// the ssh.connection events wire there.
type ConnState string

const (
	StateDisconnected ConnState = "disconnected"
	StateConnecting   ConnState = "connecting"
	StateConnected    ConnState = "connected"
	StateFailed       ConnState = "failed"
)

// ErrAuthFailed classifies remote credential rejection. The error never
// says why the server said no and never echoes key material.
var ErrAuthFailed = errors.New("ssh auth failed")

// ErrUnreachable classifies dial/transport-establishment failure —
// the host never spoke SSH to us at all.
var ErrUnreachable = errors.New("target unreachable")

// Profile is everything conn needs to establish a transport. Secret
// material is referenced, never embedded — resolution happens exactly
// once per connect inside the establishment path (§08).
type Profile struct {
	ID        string
	Host      string
	Port      int
	User      string
	AuthKind  string // key | agent | password
	SecretRef string // opaque secrets-store ref; empty for agent auth
}

// Config carries the catalog-registered knobs.
type Config struct {
	ConnectTimeout time.Duration
	Keepalive      time.Duration
}

// Manager owns one connection per profile. It is safe for concurrent
// use: concurrent Connect calls for the same profile share one dial.
type Manager struct {
	mu      sync.Mutex
	secrets *secrets.Store
	trust   *TrustStore
	cfg     Config
	conns   map[string]*connEntry
	onState func(profileID string, state ConnState, reason string)
}

// connEntry is the per-profile slot. ch is non-nil only in connected
// state; dialing deduplicates concurrent Connect callers.
type connEntry struct {
	state   ConnState
	reason  string
	conn    *Conn
	dialing chan struct{} // non-nil while a dial is in flight
}

// NewManager wires the transport manager. onState may be nil; when set
// it is invoked synchronously on every transition — implementations must
// be non-blocking (the events bus fits that shape).
func NewManager(store *secrets.Store, trust *TrustStore, cfg Config, onState func(string, ConnState, string)) *Manager {
	return &Manager{secrets: store, trust: trust, cfg: cfg, conns: map[string]*connEntry{}, onState: onState}
}

// Connect returns the live connection for the profile, dialing lazily on
// first use. A previous failure does not poison the profile — the next
// Connect retries from disconnected, honestly surfacing the new error.
// Trust and auth errors are returned typed for the routes layer to map.
func (m *Manager) Connect(ctx context.Context, p Profile) (*Conn, error) {
	for {
		m.mu.Lock()
		e, ok := m.conns[p.ID]
		if !ok {
			e = &connEntry{state: StateDisconnected}
			m.conns[p.ID] = e
		}
		if e.state == StateConnected && e.conn != nil && e.conn.alive() {
			c := e.conn
			m.mu.Unlock()
			return c, nil
		}
		if e.dialing != nil {
			// Another caller owns the dial — wait for it, then re-evaluate
			// from the top: shared success or shared honest failure.
			wait := e.dialing
			m.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		e.state = StateConnecting
		e.reason = ""
		e.conn = nil
		e.dialing = make(chan struct{})
		m.mu.Unlock()
		m.emit(p.ID, StateConnecting, "")
		break
	}
	c, reason, err := m.dial(ctx, p)
	m.mu.Lock()
	e, stillTracked := m.conns[p.ID]
	if !stillTracked {
		// Drop raced the dial: the profile's slot is gone, so this conn
		// belongs to nobody. Close it rather than resurrecting a dropped
		// connection — the same never-revive rule as transport death.
		m.mu.Unlock()
		if c != nil {
			c.client.Close()
		}
		if err != nil {
			return nil, err
		}
		return nil, errors.New("profile dropped during connect")
	}
	close(e.dialing)
	e.dialing = nil
	if err != nil {
		e.state = StateFailed
		e.reason = reason
		m.mu.Unlock()
		m.emit(p.ID, StateFailed, reason)
		return nil, err
	}
	e.state = StateConnected
	e.conn = c
	m.mu.Unlock()
	m.emit(p.ID, StateConnected, "")
	return c, nil
}

// State reports the profile's current machine state and failure reason.
func (m *Manager) State(profileID string) (ConnState, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.conns[profileID]; ok {
		return e.state, e.reason
	}
	return StateDisconnected, ""
}

// Drop tears down the profile's connection if one exists — explicit
// operator disconnect or profile deletion. Transport death elsewhere is
// the death watcher's job; both paths are equally final.
func (m *Manager) Drop(profileID string) {
	m.mu.Lock()
	e, ok := m.conns[profileID]
	if ok {
		delete(m.conns, profileID)
	}
	m.mu.Unlock()
	if ok && e.conn != nil {
		e.conn.close()
	}
	if ok {
		m.emit(profileID, StateDisconnected, "")
	}
}

// Secrets exposes the store for profile-mutation paths — write/replace/
// explicit-drop are store operations; resolution stays inside dial.
func (m *Manager) Secrets() *secrets.Store { return m.secrets }

// TrustStore exposes the trust store for the explicit trust route.
func (m *Manager) TrustStore() *TrustStore { return m.trust }

func (m *Manager) emit(profileID string, state ConnState, reason string) {
	if m.onState != nil {
		m.onState(profileID, state, reason)
	}
}

// dial performs one establishment attempt: secret resolution, auth
// construction, TCP+SSH handshake with host verification. Errors are
// classified per §08 — trust errors pass through typed, credential
// rejection is ErrAuthFailed, everything transport is ErrUnreachable.
func (m *Manager) dial(ctx context.Context, p Profile) (*Conn, string, error) {
	auths, cleanup, err := m.authMethods(p)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return nil, "secrets", err
	}
	cfg := &ssh.ClientConfig{
		User:            p.User,
		Auth:            auths,
		HostKeyCallback: m.trust.Callback(),
		Timeout:         m.cfg.ConnectTimeout,
	}
	addr := net.JoinHostPort(p.Host, fmt.Sprintf("%d", p.Port))
	d := net.Dialer{Timeout: m.cfg.ConnectTimeout}
	tcp, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, "unreachable", fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	// The SSH handshake gets its own bounded window — DialContext's
	// timeout stops applying once TCP connects.
	shakeDone := make(chan struct{})
	go func() {
		select {
		case <-shakeDone:
		case <-time.After(m.cfg.ConnectTimeout):
			tcp.Close()
		case <-ctx.Done():
			tcp.Close()
		}
	}()
	sc, chans, reqs, err := ssh.NewClientConn(tcp, addr, cfg)
	close(shakeDone)
	if err != nil {
		tcp.Close()
		var unknown *HostKeyUnknownError
		var changed *HostKeyChangedError
		switch {
		case errors.As(err, &unknown):
			return nil, "host_key_unknown", unknown
		case errors.As(err, &changed):
			return nil, "host_key_changed", changed
		case isAuthError(err):
			return nil, "ssh_auth_failed", fmt.Errorf("%w for %s@%s", ErrAuthFailed, p.User, hostOnly(addr))
		default:
			return nil, "unreachable", fmt.Errorf("%w: %v", ErrUnreachable, err)
		}
	}
	c := newConn(ssh.NewClient(sc, chans, reqs), m, p.ID, m.cfg.Keepalive)
	return c, "", nil
}

// authMethods resolves the profile's secret material exactly once, here,
// inside the establishment path — nowhere else in the system ever sees
// key or password bytes.
func (m *Manager) authMethods(p Profile) ([]ssh.AuthMethod, func(), error) {
	switch p.AuthKind {
	case "key":
		if m.secrets == nil {
			return nil, nil, errors.New("key auth needs the secret store")
		}
		pem, err := m.secrets.Get(p.SecretRef)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve key secret: %w", err)
		}
		signer, err := ssh.ParsePrivateKey(pem)
		if err != nil {
			return nil, nil, fmt.Errorf("key material is not a valid unencrypted PEM private key (passphrase-protected keys are unsupported — use agent auth)")
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil, nil
	case "password":
		if m.secrets == nil {
			return nil, nil, errors.New("password auth needs the secret store")
		}
		pw, err := m.secrets.Get(p.SecretRef)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve password secret: %w", err)
		}
		return []ssh.AuthMethod{ssh.Password(string(pw))}, nil, nil
	case "agent":
		sock := os.Getenv("SSH_AUTH_SOCK")
		if sock == "" {
			return nil, nil, errors.New("agent auth needs SSH_AUTH_SOCK — absent in most container placements")
		}
		conn, err := net.Dial("unix", sock)
		if err != nil {
			return nil, nil, fmt.Errorf("agent socket: %w", err)
		}
		return []ssh.AuthMethod{ssh.PublicKeysCallback(agent.NewClient(conn).Signers)}, func() { conn.Close() }, nil
	default:
		return nil, nil, fmt.Errorf("unknown auth kind %q", p.AuthKind)
	}
}

func isAuthError(err error) bool {
	// x/crypto/ssh has no exported typed error for method exhaustion —
	// classification matches the exact client-side shape conservatively.
	return errors.Is(err, ssh.ErrNoAuth) || strings.Contains(err.Error(), "unable to authenticate")
}

func hostOnly(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}
