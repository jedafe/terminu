// Ref: .teos/sections/08-infrastructure-view.md — x/crypto interoperation
// with real sshd is a release contract, not an implementation assumption.
package server

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/conn"
)

type openSSHFixture struct {
	port      int
	proxyPort int
	keyPEM    string
	user      string
	cmd       *exec.Cmd
	done      chan error
	stderr    *bytes.Buffer

	proxyLn net.Listener
	mu      sync.Mutex
	conns   map[net.Conn]struct{}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// startRealOpenSSH runs the host's real OpenSSH daemon as the current
// unprivileged user with an isolated host key, client key, config, and
// authorized_keys file. The test is skipped where the host does not ship
// sshd; where it does, lifecycle semantics are proven against the server
// operators actually run rather than only the in-process fixture.
func startRealOpenSSH(t *testing.T) *openSSHFixture {
	t.Helper()
	sshdPath := ""
	for _, candidate := range []string{"/usr/sbin/sshd", "/usr/local/sbin/sshd", "/sbin/sshd"} {
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			sshdPath = candidate
			break
		}
	}
	if sshdPath == "" {
		t.Skip("real OpenSSH sshd is not installed on this host")
	}
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen is not installed on this host")
	}
	me, err := user.Current()
	if err != nil || me.Username == "" {
		t.Skip("cannot resolve the current POSIX user for real OpenSSH auth")
	}

	// StrictModes inspects every authorized_keys parent. A t.TempDir under
	// world-writable /tmp is refused by real sshd even though the leaf mode
	// is correct, so isolate the fixture beneath the user's home instead —
	// exactly the ownership chain sshd expects in production.
	home := os.Getenv("HOME")
	if home == "" {
		t.Skip("HOME is unset; cannot create a StrictModes-safe sshd fixture")
	}
	dir, err := os.MkdirTemp(home, ".terminu-openssh-test-")
	if err != nil {
		t.Skipf("cannot create StrictModes-safe sshd fixture under HOME: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	hostKey := filepath.Join(dir, "ssh_host_ed25519_key")
	clientKey := filepath.Join(dir, "id_ed25519")
	for _, key := range []string{hostKey, clientKey} {
		if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
			t.Skipf("ssh-keygen cannot create an isolated test key: %v: %s", err, out)
		}
	}
	pub, err := os.ReadFile(clientKey + ".pub")
	if err != nil {
		t.Fatalf("read client public key: %v", err)
	}
	authKeys := filepath.Join(dir, "authorized_keys")
	if err := os.WriteFile(authKeys, pub, 0o600); err != nil {
		t.Fatalf("write authorized_keys: %v", err)
	}
	secret, err := os.ReadFile(clientKey)
	if err != nil {
		t.Fatalf("read client private key: %v", err)
	}

	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		port := freeTCPPort(t)
		configPath := filepath.Join(dir, fmt.Sprintf("sshd_config_%d", attempt))
		config := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
AuthorizedKeysFile %s
PasswordAuthentication no
PubkeyAuthentication yes
PermitRootLogin no
StrictModes yes
AllowTcpForwarding no
AllowAgentForwarding no
X11Forwarding no
UsePAM no
Subsystem sftp internal-sftp
LogLevel VERBOSE
`, port, hostKey, authKeys)
		if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
			t.Fatalf("write sshd config: %v", err)
		}
		stderr := &bytes.Buffer{}
		cmd := exec.Command(sshdPath, "-f", configPath, "-D", "-e")
		cmd.Stdout, cmd.Stderr = stderr, stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			lastErr = err
			continue
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		fixture := &openSSHFixture{
			port: port, keyPEM: string(secret), user: me.Username,
			cmd: cmd, done: done, stderr: stderr, conns: map[net.Conn]struct{}{},
		}
		ready := false
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && !ready {
			select {
			case err := <-done:
				lastErr = fmt.Errorf("sshd exited: %v: %s", err, stderr.String())
				ready = false
				goto nextAttempt
			default:
			}
			if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)), 100*time.Millisecond); err == nil {
				c.Close()
				ready = true
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		if ready {
			if err := fixture.startProxy(); err != nil {
				fixture.kill()
				t.Fatalf("start sshd TCP cut proxy: %v", err)
			}
			t.Cleanup(fixture.kill)
			return fixture
		}
		fixture.kill()
		lastErr = fmt.Errorf("sshd never listened on %d: %s", port, stderr.String())
	nextAttempt:
	}
	t.Skipf("could not start real OpenSSH sshd as an unprivileged test server: %v", lastErr)
	return nil
}

// startProxy interposes a TCP relay between Terminu and sshd. OpenSSH
// forks accepted-connection children into their own lifecycle, which makes
// "kill the daemon process" an unreliable portable way to sever an already
// established transport. The proxy gives the test the real network-failure
// semantic directly: real sshd on one side, x/crypto on the other, and a
// cut TCP pipe in between.
func (f *openSSHFixture) startProxy() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	f.proxyLn = ln
	f.proxyPort = ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", fmt.Sprint(f.port)))
			if err != nil {
				client.Close()
				continue
			}
			f.track(client)
			f.track(upstream)
			copyDone := make(chan net.Conn, 2)
			copySide := func(dst, src net.Conn) {
				_, _ = io.Copy(dst, src)
				copyDone <- dst
				_ = dst.Close()
				_ = src.Close()
			}
			go copySide(upstream, client)
			go copySide(client, upstream)
			go func(a, b net.Conn) {
				<-copyDone
				<-copyDone
				f.untrack(a)
				f.untrack(b)
			}(client, upstream)
		}
	}()
	return nil
}

func (f *openSSHFixture) track(c net.Conn) {
	f.mu.Lock()
	f.conns[c] = struct{}{}
	f.mu.Unlock()
}

func (f *openSSHFixture) untrack(c net.Conn) {
	f.mu.Lock()
	delete(f.conns, c)
	f.mu.Unlock()
}

// dropConnections is the controlled transport-death event: every live TCP
// pipe through the proxy closes without touching the Terminu client or the
// real sshd endpoint semantics themselves.
func (f *openSSHFixture) dropConnections() {
	f.mu.Lock()
	conns := make([]net.Conn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (f *openSSHFixture) kill() {
	if f == nil {
		return
	}
	if f.proxyLn != nil {
		_ = f.proxyLn.Close()
	}
	f.dropConnections()
	if f.cmd == nil || f.cmd.Process == nil {
		return
	}
	// sshd forks connection children. Kill the process group on cleanup so
	// no accepted-connection child is left holding a remote shell behind.
	_ = syscall.Kill(-f.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-f.done:
	case <-time.After(2 * time.Second):
	}
}

func trustRealOpenSSHProfile(t *testing.T, rig *sshTestRig, fixture *openSSHFixture) int64 {
	t.Helper()
	body := fmt.Sprintf(`{"name":"real-openssh","host":"127.0.0.1","port":%d,"user":%s,"auth_kind":"key","key":%s}`,
		fixture.proxyPort, jsonString(fixture.user), jsonString(fixture.keyPEM))
	status, env := rig.do(t, "POST", "/api/ssh/profiles", body)
	if status != 201 {
		t.Fatalf("create real-openssh profile %d: %v", status, env)
	}
	id := rig.profileID(t, env)
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 409 {
		t.Fatalf("real sshd first connect %d, want trust gate 409: %v", status, env)
	}
	detail := env["error"].(map[string]any)["detail"].(map[string]any)
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/trust", id), sshTrustBodyFromDetail(detail))
	if status != 200 {
		t.Fatalf("real sshd trust %d: %v", status, env)
	}
	status, env = rig.do(t, "POST", fmt.Sprintf("/api/ssh/profiles/%d/connect", id), "")
	if status != 200 {
		t.Logf("real sshd log:\n%s", fixture.stderr.String())
		t.Fatalf("real sshd trusted connect %d: %v", status, env)
	}
	return id
}

// TestRealOpenSSHLifecycleMatrix is the repeatable interop proof for the
// semantics conntest can only emulate: x/crypto client auth and channels
// against real sshd, exact exit statuses, operator channel-close
// termination, and genuine transport death. It deliberately exercises the
// full HTTP/broker/session stack, not just the conn package.
func TestRealOpenSSHLifecycleMatrix(t *testing.T) {
	fixture := startRealOpenSSH(t)
	rig := newSSHRig(t)
	profileID := trustRealOpenSSHProfile(t, rig, fixture)

	matrix := []struct {
		name     string
		argvJSON string
		state    string
		code     float64
	}{
		{"real-zero", `["sh","-c","exit 0"]`, "done", 0},
		{"real-nonzero", `["sh","-c","exit 7"]`, "error", 7},
	}
	for _, tc := range matrix {
		sessID := launchSSHArgvNamed(t, rig, profileID, tc.name, tc.argvJSON)
		data := waitSessionTerminal(t, rig, sessID)
		if data["state"] != tc.state || data["exit_code"] != tc.code {
			t.Fatalf("%s terminal row = %v, want state %s exit_code %.0f", tc.name, data, tc.state, tc.code)
		}
		if data["ended_at"] == nil || data["ended_at"] == "" {
			t.Fatalf("%s terminal row missing ended_at: %v", tc.name, data)
		}
	}

	// Operator termination against real sshd: local channel close is the
	// only termination mechanism. Real sshd commonly reports the shell's
	// signal-derived status before closing; recording that status is honest,
	// but the lifecycle state remains ended rather than transport-loss error.
	status, env := rig.do(t, "POST", "/api/sessions",
		fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh","cols":100,"rows":30}`, profileID))
	if status != 201 {
		t.Fatalf("spawn interactive real sshd session %d: %v", status, env)
	}
	sessID := env["data"].(map[string]any)["id"].(string)
	status, env = rig.do(t, "DELETE", "/api/sessions/"+sessID, "")
	if status != 200 && status != 204 {
		t.Fatalf("terminate real sshd session %d: %v", status, env)
	}
	data := waitSessionTerminal(t, rig, sessID)
	if data["state"] != "ended" {
		t.Fatalf("real sshd operator terminate row = %v, want ended", data)
	}
	if data["exit_code"] != nil {
		// A present code is structurally honest: one is recorded only when
		// sshd's real exit-status arrives. That status is usually the
		// shell's signal death — but the close cascade can also let the
		// shell exit cleanly (PTY EOF is read before the hangup is
		// processed), and then the honest report really is 0. Measured on
		// the unmodified pre-fix tree: roughly one iteration in twenty.
		// The assertion therefore does not police the value — the truth
		// being verified is the ended state and its evidence, and the
		// transport-death half below is what keeps termination semantics
		// from flattening every close into a deliberate end.
		if _, ok := data["exit_code"].(float64); !ok {
			t.Fatalf("real sshd operator terminate exit code shape wrong: %v", data["exit_code"])
		}
	}
	if ev := waitStateLogEvidence(t, rig, sessID, "terminated by operator"); ev != "terminated by operator" {
		t.Fatalf("real sshd termination evidence = %q", ev)
	}

	// Genuine transport death still has the opposite semantics: error, NULL
	// exit code, and transport-loss evidence. This is what keeps the operator
	// termination fix from flattening every close into a deliberate end.
	status, env = rig.do(t, "POST", "/api/sessions",
		fmt.Sprintf(`{"target":"ssh:%d","shell":"/bin/sh","cols":100,"rows":30}`, profileID))
	if status != 201 {
		t.Fatalf("spawn transport-death session %d: %v", status, env)
	}
	deadID := env["data"].(map[string]any)["id"].(string)
	fixture.dropConnections()
	data = waitSessionTerminal(t, rig, deadID)
	if data["state"] != "error" || data["exit_code"] != nil {
		t.Fatalf("real sshd transport-death row = %v, want error with NULL exit_code", data)
	}
	if ev := waitStateLogEvidence(t, rig, deadID, "ssh transport lost"); ev != "ssh transport lost" {
		t.Fatalf("real sshd transport-death evidence = %q", ev)
	}
	// Conn manager state is asserted directly as well: genuine transport
	// loss is `failed`, never silently resurrected and never confused with
	// an explicit operator drop back to `disconnected`. Channel death can
	// win the race against connection teardown by a few milliseconds, so
	// wait for the manager's own watcher rather than assuming goroutine order.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		state, _ := rig.connMgr.State(fmt.Sprint(profileID))
		if state == conn.StateFailed {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	state, reason := rig.connMgr.State(fmt.Sprint(profileID))
	t.Fatalf("conn state after real sshd death = %s/%s, want failed", state, reason)
}
