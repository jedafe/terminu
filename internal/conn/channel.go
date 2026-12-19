// Conn is one live multiplexed SSH transport; Channel is one session
// channel over it. Ref: .teos/sections/08-infrastructure-view.md —
// terminal dimensions propagate end-to-end, channels multiplex onto the
// profile's single connection, and channel commands are built only
// through the structured quoting layer.
package conn

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Conn wraps the client connection with liveness tracking. Transport
// death is terminal and honest: the death watcher fires the state hook
// once, and the conn never revives itself.
type Conn struct {
	client *ssh.Client
	mgr    *Manager
	id     string // profile id

	mu     sync.Mutex
	dead   bool
	reason string
	done   chan struct{}

	probeMu      sync.Mutex
	probeWait    *probeFlight // non-nil while a liveness probe is in flight
	probeTimeout time.Duration
	lastProbe    time.Time // last completed probe — the input-probe cache
}

// probeFlight is the singleflight rendezvous for one liveness probe:
// the owner publishes alive then closes done; concurrent waiters share
// the outcome rather than doubling wire traffic.
type probeFlight struct {
	done  chan struct{}
	alive bool
}

func newConn(client *ssh.Client, mgr *Manager, id string, keepalive time.Duration) *Conn {
	if keepalive <= 0 {
		keepalive = 30 * time.Second // the catalog default — never a panic
	}
	c := &Conn{client: client, mgr: mgr, id: id, done: make(chan struct{}),
		probeTimeout: probeTimeoutFor(keepalive)}
	go c.watch(keepalive)
	return c
}

// SSHClient exposes the multiplexed transport for subsystem consumers
// (the sftp file provider opens its subsystem channel here). This is not
// a layering violation: multiplexing channels over the one per-profile
// connection is exactly what the transport exists for — sessions,
// scrapes, and file ops all share it (§07). Callers must treat the
// client as borrowed: never close it, never outlive the conn's death.
func (c *Conn) SSHClient() *ssh.Client { return c.client }

// probeTimeoutFor derives the liveness-probe timeout from the cadence.
// The timeout is what turns the cadence into a real bound: SendRequest
// blocks until reply or connection death, so without it a blackholed
// peer is detectable only at TCP retransmission timeout (minutes on
// stock kernels) — the catalog's detection-bound claim would be a lie.
// A live peer answers a keepalive in milliseconds even across a WAN,
// so cadence/2 (clamped to [100ms, 5s]) is conservative by orders of
// magnitude, never aggressive.
func probeTimeoutFor(keepalive time.Duration) time.Duration {
	half := keepalive / 2
	if half < 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	if half > 5*time.Second {
		return 5 * time.Second
	}
	return half
}

// probeRoundtrip runs one keepalive@openssh.com exchange with the
// timeout applied. The probe goroutine can hang only until connection
// death — die() closes the client, which errors the pending request —
// so a timeout never leaks past the death it reports.
func (c *Conn) probeRoundtrip(timeout time.Duration) bool {
	done := make(chan error, 1)
	go func() {
		_, _, err := c.client.SendRequest("keepalive@openssh.com", true, nil)
		done <- err
	}()
	select {
	case err := <-done:
		// A failure reply still means the peer is alive — anything that
		// round-trips is liveness. Only an error or silence is death.
		return err == nil
	case <-time.After(timeout):
		return false
	}
}

// probeLiveness is the singleflight probe: concurrent callers (the
// cadence watch, input-driven probes) share one wire exchange.
func (c *Conn) probeLiveness(timeout time.Duration) bool {
	c.probeMu.Lock()
	if c.probeWait != nil {
		flight := c.probeWait
		c.probeMu.Unlock()
		<-flight.done
		return flight.alive
	}
	flight := &probeFlight{done: make(chan struct{})}
	c.probeWait = flight
	c.probeMu.Unlock()

	alive := c.probeRoundtrip(timeout)

	c.probeMu.Lock()
	flight.alive = alive
	c.probeWait = nil
	c.lastProbe = time.Now()
	c.probeMu.Unlock()
	close(flight.done)
	return alive
}

// inputProbeCache is the freshness window for input-triggered probing.
// The probe exists so a paragraph typed into a dead transport dies with
// the first keystrokes rather than the whole paragraph — detection
// granularity beyond a second is imperceptible for that purpose, since
// the keystroke already written before detection is lost either way.
// Without the cache every keystroke would cost a wire exchange: typing
// is a high-frequency event, probing is not worth that noise.
const inputProbeCache = time.Second

// probeAsync is the input-driven liveness trigger: typing into a session
// is exactly when death matters — bytes written into an undetected dead
// transport vanish silently. Singleflight dedupes concurrent probes and
// the freshness cache collapses keystroke bursts, so input cannot
// probe-flood the wire.
func (c *Conn) probeAsync(timeout time.Duration) {
	c.probeMu.Lock()
	inflight := c.probeWait != nil
	fresh := time.Since(c.lastProbe) < inputProbeCache
	c.probeMu.Unlock()
	if inflight || fresh {
		return
	}
	go func() {
		if !c.probeLiveness(timeout) {
			c.die("transport lost: keepalive probe failed after input")
		}
	}()
}

// watch owns liveness: protocol keepalives bound dead-transport
// detection, and client.Wait catches transport death however it comes —
// TCP reset, sshd restart, network loss. Whichever fires first is the
// death cause; the connection then fails honestly and permanently.
// Detection of a fully silent partition is bounded by
// cadence+probe-timeout because probes are timed — never by the
// kernel's retransmission behavior, which is minutes-scale and outside
// our control.
func (c *Conn) watch(keepalive time.Duration) {
	timeout := probeTimeoutFor(keepalive)
	waitErr := make(chan error, 1)
	go func() { waitErr <- c.client.Wait() }()
	ticker := time.NewTicker(keepalive)
	defer ticker.Stop()
	for {
		select {
		case err := <-waitErr:
			c.die(fmt.Sprintf("transport lost: %v", err))
			return
		case <-ticker.C:
			if !c.probeLiveness(timeout) {
				c.die("transport lost: keepalive probe failed or timed out")
				return
			}
		}
	}
}

// die transitions exactly once. The manager's entry updates to failed —
// the reason is the death cause, and later Connect calls retry fresh
// from disconnected rather than resurrecting anything.
func (c *Conn) die(reason string) {
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return
	}
	c.dead = true
	c.reason = reason
	close(c.done)
	c.mu.Unlock()
	c.client.Close()
	c.mgr.mu.Lock()
	tracked := false
	if e, ok := c.mgr.conns[c.id]; ok && e.conn == c {
		e.state = StateFailed
		e.reason = reason
		e.conn = nil
		tracked = true
	}
	c.mgr.mu.Unlock()
	// Only a still-tracked conn reports failure — after Drop the profile
	// is disconnected-by-decree, and a trailing failed event would be a lie.
	if tracked {
		c.mgr.emit(c.id, StateFailed, reason)
	}
}

func (c *Conn) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// close is the explicit teardown path — operator disconnect or profile
// deletion. Death is marked synchronously, exactly like the watcher-
// observed path: callers tearing down for endpoint mutation hold the
// invalidation guarantee the moment close returns, not whenever the
// watcher goroutine next schedules. The transition bookkeeping is a
// no-op either way — every caller evicts the registry entry before
// closing — and the watcher's later die() early-returns on the dead
// flag, so the two paths cannot double-report.
func (c *Conn) close() {
	c.mu.Lock()
	already := c.dead
	if !already {
		c.dead = true
		c.reason = "closed"
		close(c.done)
	}
	c.mu.Unlock()
	if !already {
		c.client.Close()
	}
}

// Done closes when the transport dies, for callers binding session
// lifecycle to transport health (§08: death is a death cause).
func (c *Conn) Done() <-chan struct{} { return c.done }

// Channel is one remote PTY session channel. It implements io.ReadWriter
// for the byte plane; Resize forwards window-change; Wait reports the
// remote exit status. All command construction happened structurally at
// Open time — there is no raw-string entry point.
type Channel struct {
	sess   *ssh.Session
	stdin  io.WriteCloser
	stdout io.Reader
	conn   *Conn

	mu             sync.Mutex
	done           chan struct{}
	result         waitResult
	closeInitiated bool // local Close — deliberately terminated, not transport loss
}

type waitResult struct {
	code int
	err  error
}

// OpenExec runs a structured remote argv under a PTY: the exec-channel
// command string is the fixture-tested QuoteCwdExec composition and
// nothing else ever reaches the wire.
func (c *Conn) OpenExec(cwd string, argv []string, cols, rows int) (*Channel, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("exec needs argv")
	}
	return c.openPTY(QuoteCwdExec(cwd, argv), cols, rows)
}

// OpenShell opens an interactive remote shell under a PTY. shell must be
// a binary path the operator chose (the session layer always carries one);
// `-l` login semantics match what an interactive ssh login provides. cwd
// is entered before the exec so the shell's process tree honestly is the
// login shell, not a wrapper.
func (c *Conn) OpenShell(cwd, shell string, cols, rows int) (*Channel, error) {
	if shell == "" {
		return nil, fmt.Errorf("shell spawn needs a shell binary")
	}
	cmd := "exec " + QuoteArgv([]string{shell, "-l"})
	if cwd != "" {
		cmd = "cd " + QuoteArg(cwd) + " && " + cmd
	}
	return c.openPTY(cmd, cols, rows)
}

// ExecCapture runs a structured remote argv WITHOUT a PTY and captures
// its stdout — the shape daemon-originated probes take (the §08 ps
// scrape). A probe must never allocate a terminal: it would pollute the
// very process table it reads with a pts session that looks like a
// user channel. Output is byte-bounded — a hostile or broken remote
// command can't turn a bounded scrape into a memory problem.
func (c *Conn) ExecCapture(ctx context.Context, argv []string, maxBytes int) ([]byte, error) {
	out, err := c.execCapture(ctx, argv, maxBytes)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ExecCapturePartial is ExecCapture with operand-level failure tolerance
// for multi-target probes (the batched pin-identity stat): stdout captured
// before a nonzero remote exit is returned alongside the exit error rather
// than discarded, because per-operand failure is already expressed by
// absence in the output — the exit status carries no information the
// output does not. Transport, channel, and read failures remain hard
// errors with no output; callers distinguish by unwrapping *ssh.ExitError.
func (c *Conn) ExecCapturePartial(ctx context.Context, argv []string, maxBytes int) ([]byte, error) {
	return c.execCapture(ctx, argv, maxBytes)
}

func (c *Conn) execCapture(ctx context.Context, argv []string, maxBytes int) ([]byte, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("capture needs argv")
	}
	if !c.alive() {
		return nil, fmt.Errorf("transport dead: %s", c.reason)
	}
	sess, err := c.client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("open channel: %w", err)
	}
	defer sess.Close()
	// ssh sessions carry no context — cancellation is the close. The
	// watchdog dies with the session either way, so its lifetime is
	// bounded by the call, not the context.
	if ctx.Done() != nil {
		watch := make(chan struct{})
		defer close(watch)
		go func() {
			select {
			case <-ctx.Done():
				sess.Close()
			case <-watch:
			}
		}()
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout: %w", err)
	}
	if err := sess.Start(QuoteArgv(argv)); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	// The read is capped BEFORE waiting — Wait alone cannot bound what
	// the remote sends, and a cap that discards silently would corrupt
	// parsing, so overflow is an honest error.
	limited, rerr := readCapped(out, maxBytes)
	if rerr != nil {
		return nil, rerr
	}
	if err := sess.Wait(); err != nil {
		return limited, fmt.Errorf("probe exit: %w", err)
	}
	return limited, nil
}

// ExecStdin runs one structured-argv remote command with binary stdin —
// the assisted-install copy stage's transport shape: fixed structured
// commands, never a shell script. stdin is streamed fully before output
// collection; output is byte-bounded exactly like ExecCapture.
func (c *Conn) ExecStdin(ctx context.Context, argv []string, stdin io.Reader, maxBytes int) ([]byte, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("exec needs argv")
	}
	if !c.alive() {
		return nil, fmt.Errorf("transport dead: %s", c.reason)
	}
	sess, err := c.client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("open channel: %w", err)
	}
	defer sess.Close()
	if ctx.Done() != nil {
		watch := make(chan struct{})
		defer close(watch)
		go func() {
			select {
			case <-ctx.Done():
				sess.Close()
			case <-watch:
			}
		}()
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout: %w", err)
	}
	in, err := sess.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin: %w", err)
	}
	if err := sess.Start(QuoteArgv(argv)); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	// stream stdin concurrently — a large payload deadlocks against a
	// full remote input buffer if written synchronously after start
	copyErr := make(chan error, 1)
	go func() {
		_, err := io.Copy(in, stdin)
		cerr := in.Close()
		if err != nil {
			copyErr <- err
			return
		}
		copyErr <- cerr
	}()
	limited, rerr := readCapped(out, maxBytes)
	if rerr != nil {
		return nil, rerr
	}
	if err := <-copyErr; err != nil {
		return nil, fmt.Errorf("stdin stream: %w", err)
	}
	if err := sess.Wait(); err != nil {
		return nil, fmt.Errorf("remote exit: %w", err)
	}
	return limited, nil
}

// readCapped drains r up to maxBytes — overflow is reported, never
// silently truncated, because a truncated table parses as a lying one.
func readCapped(r io.Reader, maxBytes int) ([]byte, error) {
	var buf []byte
	tmp := make([]byte, 8192)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if len(buf) > maxBytes {
				return nil, fmt.Errorf("probe output exceeded %d bytes", maxBytes)
			}
		}
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return nil, err
		}
	}
}

func (c *Conn) openPTY(command string, cols, rows int) (*Channel, error) {
	if !c.alive() {
		return nil, fmt.Errorf("transport dead: %s", c.reason)
	}
	sess, err := c.client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("open channel: %w", err)
	}
	modes := ssh.TerminalModes{
		ssh.ECHO:          0,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		sess.Close()
		return nil, fmt.Errorf("pty request: %w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		return nil, err
	}
	// stderr merges into the PTY stream by nature of the pty request —
	// the terminal contract expects one interleaved byte plane.
	if err := sess.Start(command); err != nil {
		sess.Close()
		return nil, fmt.Errorf("exec start: %w", err)
	}
	ch := &Channel{sess: sess, stdin: stdin, stdout: stdout, conn: c, done: make(chan struct{})}
	go func() {
		err := sess.Wait()
		r := waitResult{code: -1, err: err}
		if err == nil {
			r = waitResult{code: 0}
		} else if exitErr, ok := err.(*ssh.ExitError); ok {
			r = waitResult{code: exitErr.ExitStatus()}
		}
		ch.mu.Lock()
		ch.result = r
		close(ch.done)
		ch.mu.Unlock()
	}()
	return ch, nil
}

func (ch *Channel) Read(p []byte) (int, error) { return ch.stdout.Read(p) }

// Write carries client input to the remote process — and input is the
// sharpest honesty moment: bytes written into an undetected dead
// transport vanish with no echo and no error the operator can act on.
// Every write therefore also triggers a deduped async liveness probe —
// the silent-partition window collapses to near-zero for the exact case
// where a human is actively typing into the session.
func (ch *Channel) Write(p []byte) (int, error) {
	n, err := ch.stdin.Write(p)
	if err == nil {
		ch.conn.probeAsync(ch.conn.probeTimeout)
	}
	return n, err
}

// Resize forwards the client geometry as an SSH window-change request —
// the remote PTY sees exactly what a local PTY would.
func (ch *Channel) Resize(cols, rows int) error {
	return ch.sess.WindowChange(rows, cols)
}

// Wait blocks for the remote exit. code is the exit status; err is set
// only when the channel itself failed rather than the command.
func (ch *Channel) Wait() (int, error) {
	<-ch.done
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.result.code, ch.result.err
}

// Exited reports without blocking whether the remote command finished.
func (ch *Channel) Exited() bool {
	select {
	case <-ch.done:
		return true
	default:
		return false
	}
}

// Close terminates the channel — the remote process receives the
// channel's teardown exactly as a local PTY kill would deliver it. The
// channel remembers that the close was initiated locally: x/crypto cannot
// distinguish that outcome from a transport failure after the fact, but
// the session lifecycle must never report an operator kill as network
// death.
func (ch *Channel) Close() error {
	ch.mu.Lock()
	ch.closeInitiated = true
	ch.mu.Unlock()
	return ch.sess.Close()
}

// CloseInitiated reports whether teardown began through this client's
// Close — the operator-termination path — rather than the remote peer or
// transport failing underneath the channel.
func (ch *Channel) CloseInitiated() bool {
	ch.mu.Lock()
	defer ch.mu.Unlock()
	return ch.closeInitiated
}
