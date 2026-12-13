// Ref: .teos/sections/08-infrastructure-view.md — SSH target spawn.
// The remote half of the termio seam: one SSH session channel as a
// terminal transport. Everything the local PTY guarantees that the
// protocol cannot carry is documented honestly here rather than faked.
package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jedafe/terminu/internal/conn"
	"github.com/jedafe/terminu/internal/gate"
	"github.com/jedafe/terminu/internal/screen"
)

// remoteTermio adapts one SSH session channel to the termio seam.
// Byte plane, resize, and exit truth map directly; the two things the
// protocol cannot carry are signals (terminate/kill share the channel
// close) and a guaranteed exit status (transport death has none).
type remoteTermio struct {
	ch *conn.Channel
}

func (r *remoteTermio) Read(p []byte) (int, error)  { return r.ch.Read(p) }
func (r *remoteTermio) Write(p []byte) (int, error) { return r.ch.Write(p) }

func (r *remoteTermio) Resize(cols, rows int) error { return r.ch.Resize(cols, rows) }

// Wait maps channel completion onto exit truth. A real exit status —
// including nonzero — is a real exit. An error after a locally initiated
// close is operator termination: x/crypto cannot distinguish that close
// from transport failure on its own, but the channel can. Any other error
// (transport death, missing status, channel failure) is transport death:
// there is no honest code, and the state machine must not invent one.
func (r *remoteTermio) Wait() (int, exitOutcome) {
	code, err := r.ch.Wait()
	if err != nil {
		if r.ch.CloseInitiated() {
			return 0, exitTerminated
		}
		return 0, exitTransportDead // no honest exit code — ssh transport lost
	}
	return code, exitReal
}

// Terminate is the channel close — the SSH protocol carries no reliable
// cross-server signal mechanism, so this is both the soft and the hard
// path. The remote process dies with its PTY in practice; §08 documents
// the orphan edge as the accepted cost of no-daemon operation.
func (r *remoteTermio) Terminate() error { return r.ch.Close() }

// Kill is the same close — there is no stronger remote mechanism, and
// pretending otherwise would be exactly the fake continuity ADR-012
// forbids.
func (r *remoteTermio) Kill() error { return r.ch.Close() }

// spawnSSH establishes the remote end of one session: lazy-connect the
// profile's multiplexed transport (the trust gate lives here — an
// untrusted first spawn fails exactly like connect-test), then open the
// channel with the honest remote meaning of cwd/shell/argv. Interactive
// and argv spawns share the exec-channel path — argv composition is the
// caller's structured data end to end, and conn's quoting layer is the
// only string the wire ever sees.
func (m *Manager) spawnSSH(ctx context.Context, plan *SpawnPlan) (*ptySession, error) {
	rec := plan.rec
	pid, err := strconv.ParseInt(rec.Target.ID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("ssh target id %q", rec.Target.ID)
	}
	row, err := m.q.GetSSHProfile(ctx, pid)
	if err != nil {
		return nil, fmt.Errorf("ssh profile %s: %w", rec.Target.ID, err)
	}
	cp := conn.Profile{
		ID: strconv.FormatInt(row.ID, 10), Host: row.Host, Port: int(row.Port),
		User: row.User, AuthKind: row.AuthKind,
	}
	if row.SecretRef.Valid {
		cp.SecretRef = row.SecretRef.String
	}
	// Connect is the trust gate: host_key_unknown/host_key_changed travel
	// back typed so the spawn route answers exactly what connect-test
	// would — there is no spawn path that skips verification (§08).
	c, err := m.sshConn.Connect(ctx, cp)
	if err != nil {
		if errors.Is(err, conn.ErrConnectInvalidated) {
			return nil, fmt.Errorf("%w: %v", ErrTargetChanged, err)
		}
		return nil, err
	}
	// The row read above authorizes the dial attempt, not execution after
	// it. A mutation or deletion can commit while the handshake is in
	// flight; re-read after connect and never open a channel on the
	// pre-mutation machine. On mismatch the conn manager drop is the same
	// invalidation the mutation path performs — this closes the race where
	// that drop ran before the dial had registered.
	current, err := m.q.GetSSHProfile(ctx, pid)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			m.sshConn.Drop(cp.ID)
			return nil, fmt.Errorf("%w: ssh profile %s", ErrTargetUnknown, rec.Target.ID)
		}
		return nil, err
	}
	if !cp.EndpointEquals(current.Host, int(current.Port), current.User) {
		m.sshConn.Drop(cp.ID)
		return nil, fmt.Errorf("%w: ssh profile %s", ErrTargetChanged, rec.Target.ID)
	}
	// argv was composed at plan time — interactive spawns carry their
	// login-shell argv there too, so this path is uniform.
	ch, err := c.OpenExec(rec.Cwd, rec.Argv, rec.Cols, rec.Rows)
	if err != nil {
		return nil, fmt.Errorf("open remote channel: %w", err)
	}
	s := &ptySession{
		rec:       rec,
		tio:       &remoteTermio{ch: ch},
		buf:       newRing(m.cfg.SessionBufferKB * 1024),
		conns:     map[*Client]struct{}{},
		done:      make(chan struct{}),
		readDone:  make(chan struct{}),
		stateSubs: make(map[chan StateUpdate]struct{}),
		mgr:       m,
		scr:       screen.New(rec.Cols, rec.Rows, m.cfg.ScreenScrollback),
		gt:        gate.New(time.Duration(m.cfg.QuiescenceMS)*time.Millisecond, m.cfg.ScanBottomRows),
		gateDone:  make(chan struct{}),
	}
	return s, nil
}
