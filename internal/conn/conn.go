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
	"sort"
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

// ErrAuthUnavailable classifies local pre-dial authentication setup
// failure: the agent socket is absent, the secret store is unconfigured,
// or referenced material cannot be resolved. That is not sshd rejecting
// credentials — the routes must never collapse it into ssh_auth_failed
// or an opaque internal error.
var ErrAuthUnavailable = errors.New("ssh auth unavailable")

// ErrUnreachable classifies dial/transport-establishment failure —
// the host never spoke SSH to us at all.
var ErrUnreachable = errors.New("target unreachable")

// ErrConnectInvalidated classifies a connect operation whose endpoint or
// lifetime changed while its dial was in flight. The transport may have
// handshaken successfully, but returning it would resurrect a machine the
// operator already edited away, deleted, or revoked.
var ErrConnectInvalidated = errors.New("profile endpoint changed or dropped during connect")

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

// endpointIdentity is the transport identity portion of a profile: the
// peer and account the SSH handshake authenticates to. Credential material
// deliberately is not part of it — §08 allows credential rotation to keep
// an already-authenticated transport alive. Changing host, port, or user
// is different: the existing transport is no longer a connection to the
// profile's endpoint at all and must never be reused for it.
type endpointIdentity struct {
	hostPort string
	user     string
}

func identityOf(p Profile) endpointIdentity {
	// DNS names are case-insensitive; keep the rest of the normalized
	// known_hosts shape exact so bracketed IPv6 and non-default ports stay
	// distinct exactly as they are on the wire.
	return endpointIdentity{
		hostPort: NormalizeHostPort(strings.ToLower(p.Host), p.Port),
		user:     p.User,
	}
}

// EndpointEquals compares only transport identity, through the same
// normalization the manager uses. Callers that read a profile before a
// dial use it after the dial to prove the configured endpoint did not
// move underneath the connect operation.
func (p Profile) EndpointEquals(host string, port int, user string) bool {
	return identityOf(p) == identityOf(Profile{Host: host, Port: port, User: user})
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

// connEntry is the per-profile slot. conn is non-nil only in connected
// state; dialing deduplicates concurrent Connect callers.
type connEntry struct {
	state    ConnState
	reason   string
	conn     *Conn
	identity endpointIdentity
	dialing  chan struct{} // non-nil while a dial is in flight
}

// NewManager wires the transport manager. onState may be nil; when set
// it is invoked synchronously on every transition — implementations must
// be non-blocking (the events bus fits that shape).
func NewManager(store *secrets.Store, trust *TrustStore, cfg Config, onState func(string, ConnState, string)) *Manager {
	return &Manager{secrets: store, trust: trust, cfg: cfg, conns: map[string]*connEntry{}, onState: onState}
}

// Connect returns the live connection for the profile, dialing lazily on
// first use. Reuse is bound to the endpoint identity, not merely the
// profile id: changing host, port, or user invalidates the old transport
// because that pipe is no longer a connection to the endpoint the profile
// now names. A previous failure does not poison the profile — the next
// Connect retries from disconnected, honestly surfacing the new error.
// Trust and auth errors are returned typed for the routes layer to map.
func (m *Manager) Connect(ctx context.Context, p Profile) (*Conn, error) {
	identity := identityOf(p)
	var dialEntry *connEntry
	for {
		m.mu.Lock()
		e, ok := m.conns[p.ID]
		if !ok {
			e = &connEntry{state: StateDisconnected, identity: identity}
			m.conns[p.ID] = e
		}
		if e.identity != identity {
			// Endpoint mutation is transport invalidation. Evict the slot
			// before closing so the old connection's death watcher cannot
			// write a misleading failed state over the new endpoint, and so
			// a dial finishing late cannot resurrect the old identity.
			delete(m.conns, p.ID)
			stale := e
			staleConn, staleState := stale.conn, stale.state
			e = &connEntry{state: StateDisconnected, identity: identity}
			m.conns[p.ID] = e
			m.mu.Unlock()
			if staleConn != nil {
				staleConn.close()
			}
			if staleState == StateConnecting || staleState == StateConnected {
				m.emit(p.ID, StateDisconnected, "")
			}
			continue
		}
		if e.state == StateConnected && e.conn != nil && e.conn.alive() {
			c := e.conn
			m.mu.Unlock()
			return c, nil
		}
		if e.dialing != nil {
			// Another caller owns the dial for this same endpoint — wait
			// for it. The waiter belongs to that entry's generation: if a
			// drop or endpoint mutation replaced it in the meantime, this
			// stale operation must end rather than create a fresh entry for
			// the old endpoint snapshot and resurrect the invalidated machine.
			wait := e.dialing
			owner := e
			m.mu.Unlock()
			select {
			case <-wait:
				m.mu.Lock()
				current := m.conns[p.ID]
				m.mu.Unlock()
				if current != owner {
					return nil, ErrConnectInvalidated
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		e.state = StateConnecting
		e.reason = ""
		e.conn = nil
		e.dialing = make(chan struct{})
		dialEntry = e
		m.mu.Unlock()
		m.emit(p.ID, StateConnecting, "")
		break
	}
	c, reason, err := m.dial(ctx, p)
	m.mu.Lock()
	close(dialEntry.dialing)
	dialEntry.dialing = nil
	e, stillTracked := m.conns[p.ID]
	if !stillTracked || e != dialEntry {
		// Drop or endpoint mutation raced the dial: this conn belongs to a
		// transport identity the profile no longer occupies. Close it rather
		// than resurrecting the stale endpoint — the same never-revive rule
		// as transport death.
		m.mu.Unlock()
		if c != nil {
			c.client.Close()
		}
		if err != nil {
			return nil, err
		}
		return nil, ErrConnectInvalidated
	}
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

// DropEndpoint tears down every live or in-flight transport bound to the
// exact normalized host+port endpoint and returns the affected profile ids.
// Trust revocation uses this manager-side identity match rather than a
// database profile enumeration: a connect that began before revocation is
// already represented here, while one that begins afterwards must pass the
// post-revocation trust verifier. User is deliberately not part of the
// match — host-key trust vouches for the machine endpoint, not one account
// on it. Failed/disconnected entries keep their existing state because they
// own no transport for revocation to impugn.
func (m *Manager) DropEndpoint(hostPort string) []string {
	hostPort = strings.ToLower(NormalizeHostPortString(hostPort))
	type victim struct {
		id   string
		conn *Conn
	}
	victims := []victim{}
	m.mu.Lock()
	for id, e := range m.conns {
		if e.identity.hostPort != hostPort {
			continue
		}
		if e.state != StateConnecting && e.state != StateConnected {
			continue
		}
		delete(m.conns, id)
		victims = append(victims, victim{id: id, conn: e.conn})
	}
	m.mu.Unlock()
	ids := make([]string, 0, len(victims))
	for _, v := range victims {
		ids = append(ids, v.id)
		if v.conn != nil {
			v.conn.close()
		}
	}
	for _, v := range victims {
		m.emit(v.id, StateDisconnected, "")
	}
	sort.Strings(ids)
	return ids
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
		return nil, "auth_unavailable", fmt.Errorf("%w: %v", ErrAuthUnavailable, err)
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
