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
}

func newConn(client *ssh.Client, mgr *Manager, id string, keepalive time.Duration) *Conn {
	if keepalive <= 0 {
		keepalive = 30 * time.Second // the catalog default — never a panic
	}
	c := &Conn{client: client, mgr: mgr, id: id, done: make(chan struct{})}
	go c.watch(keepalive)
	return c
}

// watch owns liveness: protocol keepalives bound dead-transport
// detection, and client.Wait catches transport death however it comes —
// TCP reset, sshd restart, network loss. Whichever fires first is the
// death cause; the connection then fails honestly and permanently.
func (c *Conn) watch(keepalive time.Duration) {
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
			// keepalive@openssh.com with wantreply — a dead transport
			// errors here even when no data is flowing.
			if _, _, err := c.client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				c.die(fmt.Sprintf("transport lost: keepalive: %v", err))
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
// deletion. It shares the death machinery so the state transition is
// identical however the end comes.
func (c *Conn) close() {
	c.mu.Lock()
	already := c.dead
	c.mu.Unlock()
	if !already {
		c.client.Close()
		// The watcher observes the close and completes the transition.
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

	mu     sync.Mutex
	done   chan struct{}
	result waitResult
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
		return nil, fmt.Errorf("probe exit: %w", err)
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

func (ch *Channel) Read(p []byte) (int, error)  { return ch.stdout.Read(p) }
func (ch *Channel) Write(p []byte) (int, error) { return ch.stdin.Write(p) }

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
// channel's teardown exactly as a local PTY kill would deliver it.
func (ch *Channel) Close() error {
	return ch.sess.Close()
}
