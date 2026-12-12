// In-process SSH server fixture. Not a mock of conn — a real x/crypto/ssh
// server speaking the real protocol, so client behavior is verified
// against the wire truth: handshakes, host-key presentation, auth
// negotiation, channel/pty/exec semantics, and real remote bytes. Exec
// commands run through the host's real /bin/sh, which makes the quoting
// layer's round-trip identity an actual POSIX-shell proof rather than a
// fixture-shaped assertion.
package conn

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os/exec"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

type testSSHServer struct {
	t         *testing.T
	listener  net.Listener
	hostKey   ssh.Signer
	password  string
	acceptKey ssh.PublicKey

	mu       sync.Mutex
	execCmds []string // every exec command string received, in order
	conns    []net.Conn
	ptyCols  int // most recent pty-req width
	ptyRows  int // most recent pty-req height
	winCols  int // most recent window-change width
	winRows  int // most recent window-change height
}

func newTestSSHServer(t *testing.T) *testSSHServer {
	t.Helper()
	_, hostKeyBytes, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(hostKeyBytes)
	if err != nil {
		t.Fatal(err)
	}
	s := &testSSHServer{t: t, hostKey: signer}
	return s
}

// regenHostKey swaps the server's identity — the changed-key path needs
// a same-address server presenting a different key.
func (s *testSSHServer) regenHostKey(t *testing.T) {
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

func (s *testSSHServer) start(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.listener = ln
	go s.acceptLoop()
}

func (s *testSSHServer) addr() (string, int) {
	a := s.listener.Addr().(*net.TCPAddr)
	return "127.0.0.1", a.Port
}

func (s *testSSHServer) close() {
	if s.listener != nil {
		s.listener.Close()
	}
	s.mu.Lock()
	for _, c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
}

// killConns drops live client connections without stopping the listener —
// the transport-death test needs the server to vanish mid-session while
// the address stays technically reachable.
func (s *testSSHServer) killConns() {
	s.mu.Lock()
	for _, c := range s.conns {
		c.Close()
	}
	s.conns = nil
	s.mu.Unlock()
}

func (s *testSSHServer) acceptLoop() {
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

func (s *testSSHServer) serverConfig() *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if s.password != "" && string(pass) == s.password {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected")
		},
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if s.acceptKey != nil && bytes.Equal(key.Marshal(), s.acceptKey.Marshal()) {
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

func (s *testSSHServer) handleConn(conn net.Conn) {
	cfg := s.serverConfig()
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return // handshake failure is the test's business, not the server's
	}
	go ssh.DiscardRequests(reqs)
	for ch := range chans {
		if ch.ChannelType() != "session" {
			ch.Reject(ssh.UnknownChannelType, "only session channels")
			continue
		}
		go s.handleSession(ch)
	}
}

func (s *testSSHServer) handleSession(newCh ssh.NewChannel) {
	ch, reqs, err := newCh.Accept()
	if err != nil {
		return
	}
	go func() {
		var cmd *exec.Cmd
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
				}
				if req.WantReply {
					req.Reply(true, nil)
				}
			case "env":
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
