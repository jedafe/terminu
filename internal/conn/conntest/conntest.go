// Package conntest is the in-process SSH server fixture. Not a mock —
// a real x/crypto/ssh server speaking the real protocol, so client
// behavior is verified against the wire truth: handshakes, host-key
// presentation, auth negotiation, channel/pty/exec semantics, and real
// remote bytes. Exec commands run through the host's real /bin/sh,
// which makes quoting-layer round-trip identity an actual POSIX-shell
// proof rather than a fixture-shaped assertion. Shared between conn's
// own tests and the server package's route-level integration tests.
package conntest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"

	"github.com/pkg/sftp"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/crypto/ssh"
)

type Server struct {
	t         *testing.T
	listener  net.Listener
	hostKey   ssh.Signer
	password  string
	acceptKey ssh.PublicKey

	// workDir is the exec-session starting directory — production sshd
	// starts sessions in the account home; tests anchor relative-path
	// honesty in a scratch root instead of the repo or real home
	workDir string

	mu       sync.Mutex
	execCmds []string // every exec command string received, in order
	conns    []net.Conn
	ptyCols  int // most recent pty-req width
	ptyRows  int // most recent pty-req height
	winCols  int // most recent window-change width
	winRows  int // most recent window-change height
}

func NewServer(t *testing.T) *Server {
	t.Helper()
	_, hostKeyBytes, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostKeyBytes)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{t: t, hostKey: signer}
	return s
}

// SetWorkDir anchors exec sessions like a real sshd anchoring them in
// the account home — tests use it so relative remote paths resolve in a
// scratch root rather than the repository or the operator's real home.
func (s *Server) SetWorkDir(dir string) { s.workDir = dir }

// HostKey exposes the public half of the fixture identity. Tests use it
// to record endpoint-exact trust decisions when traffic is intentionally
// proxied rather than dialed directly.
func (s *Server) HostKey() ssh.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostKey.PublicKey()
}

// RegenHostKey swaps the server's identity — the changed-key path needs
// a same-address server presenting a different key.
func (s *Server) RegenHostKey(t *testing.T) {
	_, keyBytes, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(keyBytes)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.hostKey = signer
	s.mu.Unlock()
}

func (s *Server) Start(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.listener = ln
	go s.acceptLoop()
}

func (s *Server) Addr() (string, int) {
	a := s.listener.Addr().(*net.TCPAddr)
	return "127.0.0.1", a.Port
}

func (s *Server) Close() {
	if s.listener != nil {
		s.listener.Close()
	}
	s.mu.Lock()
	for _, c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
}

// SetPassword configures the one accepted password (empty rejects all).
func (s *Server) SetPassword(pw string) {
	s.mu.Lock()
	s.password = pw
	s.mu.Unlock()
}

// SetAcceptKey configures the one accepted public key.
func (s *Server) SetAcceptKey(key ssh.PublicKey) {
	s.mu.Lock()
	s.acceptKey = key
	s.mu.Unlock()
}

// ExecCmds returns every exec command string received, in order.
func (s *Server) ExecCmds() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.execCmds...)
}

// PtyDims reports the most recent pty-req geometry the wire carried.
func (s *Server) PtyDims() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ptyCols, s.ptyRows
}

// WinDims reports the most recent window-change geometry.
func (s *Server) WinDims() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.winCols, s.winRows
}

// KillConns drops live client connections without stopping the listener —
// the transport-death test needs the server to vanish mid-session while
// the address stays technically reachable.
func (s *Server) KillConns() {
	s.mu.Lock()
	for _, c := range s.conns {
		c.Close()
	}
	s.conns = nil
	s.mu.Unlock()
}

func (s *Server) acceptLoop() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, conn)
		s.mu.Unlock()
		go s.handleConn(conn)
	}
}

func (s *Server) serverConfig() *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			s.mu.Lock()
			want := s.password
			s.mu.Unlock()
			if want != "" && string(pass) == want {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected")
		},
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			accept := s.acceptKey
			s.mu.Unlock()
			if accept != nil && bytes.Equal(key.Marshal(), accept.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("key rejected")
		},
	}
	s.mu.Lock()
	cfg.AddHostKey(s.hostKey)
	s.mu.Unlock()
	return cfg
}

func (s *Server) handleConn(conn net.Conn) {
	cfg := s.serverConfig()
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return // handshake failure is the test's business, not the server's
	}
	// DiscardRequests replies failure to want-reply global requests —
	// protocol-honest for a fixture that implements no global-request
	// semantics: a failure round-trip is still liveness, exactly what a
	// generic SSH server gives the keepalive probe.
	go ssh.DiscardRequests(reqs)
	for ch := range chans {
		if ch.ChannelType() != "session" {
			ch.Reject(ssh.UnknownChannelType, "only session channels")
			continue
		}
		go s.handleSession(ch)
	}
}

func (s *Server) handleSession(newCh ssh.NewChannel) {
	ch, reqs, err := newCh.Accept()
	if err != nil {
		return
	}
	go func() {
		var cmd *exec.Cmd
		var ptmx *os.File
		var ptyWanted bool
		var ptyCols, ptyRows int
		defer func() {
			if cmd != nil && cmd.Process != nil {
				cmd.Process.Kill()
			}
			ch.Close()
		}()
		for req := range reqs {
			switch req.Type {
			case "pty-req":
				// RFC 4254 pty-req: string term, then uint32 cols/rows.
				if len(req.Payload) >= 4 {
					n := int(req.Payload[0])<<24 | int(req.Payload[1])<<16 | int(req.Payload[2])<<8 | int(req.Payload[3])
					if len(req.Payload) >= 4+n+8 {
						dims := req.Payload[4+n:]
						cols := int(dims[0])<<24 | int(dims[1])<<16 | int(dims[2])<<8 | int(dims[3])
						rows := int(dims[4])<<24 | int(dims[5])<<16 | int(dims[6])<<8 | int(dims[7])
						s.mu.Lock()
						s.ptyCols, s.ptyRows = cols, rows
						s.mu.Unlock()
						ptyWanted = true
						ptyCols, ptyRows = cols, rows
					}
				}
				if req.WantReply {
					req.Reply(true, nil)
				}
			case "window-change":
				if len(req.Payload) >= 8 {
					cols := int(req.Payload[0])<<24 | int(req.Payload[1])<<16 | int(req.Payload[2])<<8 | int(req.Payload[3])
					rows := int(req.Payload[4])<<24 | int(req.Payload[5])<<16 | int(req.Payload[6])<<8 | int(req.Payload[7])
					s.mu.Lock()
					s.winCols, s.winRows = cols, rows
					s.mu.Unlock()
					if ptmx != nil {
						// The geometry contract is real: a resize the wire
						// carried reaches the actual terminal the remote
						// process group lives on.
						_ = pty.Setsize(ptmx, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
					}
				}
				if req.WantReply {
					req.Reply(true, nil)
				}
			case "env":
				if req.WantReply {
					req.Reply(false, nil)
				}
			case "subsystem":
				// RFC 4254 subsystem: length-prefixed string, "sftp" is
				// the only one this fixture speaks. Serving it makes the
				// fixture a real file-transfer peer rather than an exec-
				// only shell — the file-manager soak depends on wire-true
				// subsystem behavior.
				if len(req.Payload) >= 4 {
					n := int(req.Payload[0])<<24 | int(req.Payload[1])<<16 | int(req.Payload[2])<<8 | int(req.Payload[3])
					if len(req.Payload) >= 4+n && string(req.Payload[4:4+n]) == "sftp" {
						if req.WantReply {
							req.Reply(true, nil)
						}
						s.mu.Lock()
						wd := s.workDir
						s.mu.Unlock()
						var srv *sftp.Server
						var err error
						if wd != "" {
							srv, err = sftp.NewServer(ch, sftp.WithServerWorkingDirectory(wd))
						} else {
							srv, err = sftp.NewServer(ch)
						}
						if err == nil {
							srv.Serve()
						}
						return // the subsystem owns the channel now
					}
				}
				if req.WantReply {
					req.Reply(false, nil)
				}
			case "exec":
				// The exec payload is a length-prefixed string per RFC 4254.
				if len(req.Payload) < 4 {
					req.Reply(false, nil)
					continue
				}
				n := int(req.Payload[0])<<24 | int(req.Payload[1])<<16 | int(req.Payload[2])<<8 | int(req.Payload[3])
				if len(req.Payload) < 4+n {
					req.Reply(false, nil)
					continue
				}
				cmdStr := string(req.Payload[4 : 4+n])
				s.mu.Lock()
				s.execCmds = append(s.execCmds, cmdStr)
				s.mu.Unlock()
				req.Reply(true, nil)
				cmd = exec.Command("/bin/sh", "-c", cmdStr)
				if s.workDir != "" {
					cmd.Dir = s.workDir
				}
				if ptyWanted {
					// A pty-req channel runs on a REAL kernel terminal:
					// the process gets a controlling pts, job control is
					// real, and the host's ps table shows the truth —
					// remote-detection evidence is end-to-end, not shaped.
					ptmx = startOnPTY(cmd, ptyCols, ptyRows)
					if ptmx == nil {
						sendExitStatus(ch, 127)
						return
					}
					relayPTY(cmd, ch, ptmx)
					continue
				}
				// Direct writers/readers, never StdoutPipe: os/exec then
				// owns the copying goroutines and Wait cannot return before
				// every byte is flushed to the channel. The StdoutPipe
				// shape is the documented race — Wait closes pipe fds
				// while reads are in flight and output evaporates
				// nondeterministically.
				cmd.Stdout = ch
				cmd.Stderr = ch
				// Stdin stays a manually managed pipe, never cmd.Stdin =
				// the channel: exec-owned stdin copying makes Wait block
				// on a copier that is itself blocked reading the channel —
				// a self-deadlock for any command that exits before its
				// client. We own the copier; channel teardown ends it.
				stdin, _ := cmd.StdinPipe()
				if err := cmd.Start(); err != nil {
					sendExitStatus(ch, 127)
					return
				}
				go func() { io.Copy(stdin, ch); stdin.Close() }()
				// Wait in its own goroutine — the request loop must keep
				// answering window-change and friends while the command runs,
				// exactly like a real sshd's per-channel state machine.
				go func() {
					err := cmd.Wait()
					code := 0
					if err != nil {
						if exitErr, ok := err.(*exec.ExitError); ok {
							code = exitErr.ExitCode()
						} else {
							code = 255
						}
					}
					sendExitStatus(ch, uint32(code))
					// A real sshd closes the channel once the command ends —
					// exit-status without close leaves readers blocked on an
					// EOF that never comes.
					ch.Close()
				}()
				continue
			case "shell":
				req.Reply(true, nil)
				cmd = exec.Command("/bin/sh", "-l")
				if ptyWanted {
					ptmx = startOnPTY(cmd, ptyCols, ptyRows)
					if ptmx == nil {
						sendExitStatus(ch, 127)
						return
					}
					relayPTY(cmd, ch, ptmx)
					continue
				}
				cmd.Stdout = ch
				cmd.Stderr = ch
				stdin, _ := cmd.StdinPipe()
				if err := cmd.Start(); err != nil {
					sendExitStatus(ch, 127)
					return
				}
				go func() { io.Copy(stdin, ch); stdin.Close() }()
				go func() {
					cmd.Wait()
					sendExitStatus(ch, 0)
					ch.Close()
				}()
				continue
			default:
				if req.WantReply {
					req.Reply(false, nil)
				}
			}
		}
	}()
}

func sendExitStatus(ch ssh.Channel, code uint32) {
	payload := []byte{byte(code >> 24), byte(code >> 16), byte(code >> 8), byte(code)}
	ch.SendRequest("exit-status", false, payload)
}

// startOnPTY launches cmd with a real kernel pty as its controlling
// terminal — creack/pty is already the session layer's own mechanism,
// so the fixture's terminal truth is the same kernel truth production
// local sessions run on.
func startOnPTY(cmd *exec.Cmd, cols, rows int) *os.File {
	if cols > 0 && rows > 0 {
		ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
		if err == nil {
			return ptmx
		}
		return nil
	}
	ptmx, err := pty.Start(cmd)
	if err != nil {
		return nil
	}
	return ptmx
}

// relayPTY bridges the kernel terminal and the SSH channel both ways,
// preserving the drain discipline the pipe paths document: every byte
// the dying process wrote must reach the channel before close — the
// exit-status then close ordering a real sshd follows.
func relayPTY(cmd *exec.Cmd, ch ssh.Channel, ptmx *os.File) {
	// Output: kernel terminal → channel. ptmx reads end in EIO once the
	// last slave closes — that is the EOF truth of a terminal, not an
	// error worth surfacing.
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		_, _ = io.Copy(ch, ptmx)
	}()
	go func() { _, _ = io.Copy(ptmx, ch) }()
	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			} else {
				code = 255
			}
		}
		// Drain first: Wait returning does not mean the terminal buffer
		// is empty — closing the channel here would truncate output the
		// process honestly wrote. The wait is bounded for grandchildren
		// still holding the slave, then the master closes underneath
		// the copy — the same compromise the session layer documents.
		select {
		case <-outDone:
		case <-time.After(500 * time.Millisecond):
		}
		_ = ptmx.Close()
		sendExitStatus(ch, uint32(code))
		ch.Close()
	}()
}
