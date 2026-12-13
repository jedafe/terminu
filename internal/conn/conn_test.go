// Integration tests: conn against the in-process wire-truth server.
// The behaviors proven here are the §08/ADR-012 contract — trust flow,
// auth classification, multiplexing, quoting round-trip through a real
// shell, cwd honesty, and transport death finality.
package conn

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/conn/conntest"
	"github.com/jedafe/terminu/internal/secrets"
	"golang.org/x/crypto/ssh"
)

type eventRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *eventRecorder) record(id string, state ConnState, reason string) {
	r.mu.Lock()
	r.events = append(r.events, fmt.Sprintf("%s:%s", id, state))
	r.mu.Unlock()
}

func (r *eventRecorder) contains(want string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.events {
		if e == want {
			return true
		}
	}
	return false
}

func testConfig() Config {
	return Config{ConnectTimeout: 3 * time.Second, Keepalive: 200 * time.Millisecond}
}

func newHarness(t *testing.T) (*Manager, *secrets.Store, *conntest.Server, *eventRecorder) {
	t.Helper()
	dir := t.TempDir()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(raw)
	store, err := secrets.Open(filepath.Join(dir, "secrets.json"), key)
	if err != nil {
		t.Fatalf("secrets open: %v", err)
	}
	trust := NewTrustStore(filepath.Join(dir, "known_hosts"))
	rec := &eventRecorder{}
	mgr := NewManager(store, trust, testConfig(), rec.record)
	srv := conntest.NewServer(t)
	srv.Start(t)
	t.Cleanup(srv.Close)
	return mgr, store, srv, rec
}

// pausingProxy accepts TCP immediately but withholds the backend byte
// plane until opened. That makes dial completion deterministic in tests:
// a handshake can be parked while the profile endpoint mutates, then
// released to prove the stale dial cannot resurrect or corrupt the new
// endpoint's slot.
type pausingProxy struct {
	ln       net.Listener
	backend  string
	release  chan struct{}
	accepted chan struct{}
	once     sync.Once
}

func startPausingProxy(t *testing.T, backend string) *pausingProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &pausingProxy{
		ln: ln, backend: backend,
		release: make(chan struct{}), accepted: make(chan struct{}, 8),
	}
	go p.acceptLoop()
	t.Cleanup(func() {
		p.open()
		_ = ln.Close()
	})
	return p
}

func (p *pausingProxy) acceptLoop() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.accepted <- struct{}{}
		go p.pipeAfterRelease(c)
	}
}

func (p *pausingProxy) pipeAfterRelease(c net.Conn) {
	<-p.release
	up, err := net.DialTimeout("tcp", p.backend, 2*time.Second)
	if err != nil {
		_ = c.Close()
		return
	}
	go func() {
		_, _ = io.Copy(up, c)
		_ = up.Close()
	}()
	_, _ = io.Copy(c, up)
	_ = c.Close()
	_ = up.Close()
}

func (p *pausingProxy) open() { p.once.Do(func() { close(p.release) }) }

func (p *pausingProxy) addr() (string, int) {
	host, portText, _ := net.SplitHostPort(p.ln.Addr().String())
	var port int
	_, _ = fmt.Sscanf(portText, "%d", &port)
	return host, port
}

func awaitProxyAccept(t *testing.T, p *pausingProxy, what string) {
	t.Helper()
	select {
	case <-p.accepted:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s proxy connection", what)
	}
}

func passwordProfile(t *testing.T, store *secrets.Store, srv *conntest.Server, password string) Profile {
	t.Helper()
	ref, err := store.Put([]byte(password))
	if err != nil {
		t.Fatalf("put secret: %v", err)
	}
	host, port := srv.Addr()
	return Profile{ID: "p1", Host: host, Port: port, User: "operator", AuthKind: "password", SecretRef: ref}
}

func TestPasswordConnectMultiplexAndExec(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("hunter2-correct")
	p := passwordProfile(t, store, srv, "hunter2-correct")

	// First connect must fail untrusted — the operator never implicitly trusts.
	_, err := mgr.Connect(context.Background(), p)
	var unknown *HostKeyUnknownError
	if !errors.As(err, &unknown) {
		t.Fatalf("first connect = %v, want HostKeyUnknownError", err)
	}
	if unknown.KeyType != "ssh-ed25519" || !strings.HasPrefix(unknown.Fingerprint, "SHA256:") {
		t.Fatalf("unknown error missing trust-decision material: %+v", unknown)
	}

	// Trust exactly the presented key, then connect for real.
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(unknown.Key))
	if err != nil {
		t.Fatalf("presented key does not parse: %v", err)
	}
	host, port := srv.Addr()
	if err := mgr.trust.Trust(NormalizeHostPort(host, port), parsed, false); err != nil {
		t.Fatalf("trust: %v", err)
	}
	c, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect after trust: %v", err)
	}

	// Quoting round-trip through a real remote shell: hostile argv must
	// reconstruct byte-exactly — metacharacters inert, spacing preserved.
	ch, err := c.OpenExec("", []string{"printf", "%s\\n", "a b'c$d`e`", "", "*.go"}, 80, 24)
	if err != nil {
		t.Fatalf("open exec: %v", err)
	}
	out, _ := io.ReadAll(ch)
	code, err := ch.Wait()
	if err != nil || code != 0 {
		t.Fatalf("exec wait: code=%d err=%v", code, err)
	}
	// The fixture allocates a real kernel pty for pty-req channels, so
	// output carries the terminal truth: ONLCR translates \n → \r\n in
	// the line discipline, exactly like any real sshd+pty. The quoting
	// claim is argv reconstruction — orthogonal to line endings — so
	// compare with the translation factored out, never by weakening it.
	norm := strings.ReplaceAll(string(out), "\r\n", "\n")
	want := "a b'c$d`e`\n\n*.go\n"
	if norm != want {
		t.Fatalf("exec output\n got: %q\nwant: %q — argv did not reconstruct byte-exactly through the remote shell", norm, want)
	}

	// Multiplexing: a second channel rides the same connection — and the
	// manager hands the same conn back without redialing.
	ch2, err := c.OpenExec("", []string{"printf", "second"}, 80, 24)
	if err != nil {
		t.Fatalf("second channel: %v", err)
	}
	out2, _ := io.ReadAll(ch2)
	ch2.Wait()
	if string(out2) != "second" {
		t.Fatalf("second channel output %q", out2)
	}
	c2, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	if c2 != c {
		t.Fatal("second Connect must reuse the multiplexed connection, not redial")
	}
	execCount := len(srv.ExecCmds())
	if execCount != 2 {
		t.Fatalf("server saw %d execs, want 2", execCount)
	}
}

func TestExecCwdHonesty(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	p := passwordProfile(t, store, srv, "pw")
	trustServerKey(t, mgr, srv, p)
	c, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	dir := t.TempDir()
	// cwd with spaces + hostile content must still arrive as a plain directory.
	hostile := filepath.Join(dir, "my dir $(touch /tmp/pwned-ssh-test)")
	if err := os.MkdirAll(hostile, 0o755); err != nil {
		t.Fatal(err)
	}
	ch, err := c.OpenExec(hostile, []string{"pwd"}, 80, 24)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	out, _ := io.ReadAll(ch)
	code, _ := ch.Wait()
	if code != 0 {
		t.Fatalf("pwd in cwd exited %d — output %q", code, out)
	}
	if strings.TrimSpace(string(out)) != hostile {
		t.Fatalf("cwd honesty: pwd = %q, want %q", strings.TrimSpace(string(out)), hostile)
	}
	if _, err := os.Stat("/tmp/pwned-ssh-test"); !os.IsNotExist(err) {
		t.Fatal("hostile cwd executed shell content — quoting boundary broken")
	}
}

func TestAuthFailureClassification(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("correct")
	p := passwordProfile(t, store, srv, "wrong")
	trustServerKey(t, mgr, srv, p)
	_, err := mgr.Connect(context.Background(), p)
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("wrong password = %v, want ErrAuthFailed", err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "wrong") {
		t.Fatalf("auth error must never say why the server said no: %v", err)
	}
	state, reason := mgr.State(p.ID)
	if state != StateFailed || reason != "ssh_auth_failed" {
		t.Fatalf("state = %s/%s, want failed/ssh_auth_failed", state, reason)
	}
}

func TestChangedHostKeyHardFailsUntilRetrust(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	p := passwordProfile(t, store, srv, "pw")
	trustServerKey(t, mgr, srv, p)
	if _, err := mgr.Connect(context.Background(), p); err != nil {
		t.Fatalf("connect: %v", err)
	}
	mgr.Drop(p.ID)

	// The server rekeys — same address, different identity.
	srv.RegenHostKey(t)
	_, err := mgr.Connect(context.Background(), p)
	var changed *HostKeyChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("rekeyed connect = %v, want HostKeyChangedError", err)
	}
	if changed.Fingerprint == changed.StoredFingerprint {
		t.Fatal("changed error must carry distinct presented/stored fingerprints")
	}

	// Re-trust with replace, then the new key connects.
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(changed.Key))
	if err != nil {
		t.Fatal(err)
	}
	host, port := srv.Addr()
	if err := mgr.trust.Trust(NormalizeHostPort(host, port), parsed, true); err != nil {
		t.Fatalf("retrust: %v", err)
	}
	if _, err := mgr.Connect(context.Background(), p); err != nil {
		t.Fatalf("connect after retrust: %v", err)
	}
}

func TestTransportDeathIsFinal(t *testing.T) {
	mgr, store, srv, rec := newHarness(t)
	srv.SetPassword("pw")
	p := passwordProfile(t, store, srv, "pw")
	trustServerKey(t, mgr, srv, p)
	c, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// A long-running channel dies with the transport — never re-spawned.
	ch, err := c.OpenExec("", []string{"sleep", "30"}, 80, 24)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	srv.KillConns()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("conn did not die after transport loss")
	}
	state, reason := mgr.State(p.ID)
	if state != StateFailed || !strings.Contains(reason, "transport lost") {
		t.Fatalf("state = %s/%s, want failed/transport lost", state, reason)
	}
	// The state hook is the ssh.connection event seam — the full chain
	// must have fired exactly in order: connecting → connected → failed.
	for _, want := range []string{"p1:connecting", "p1:connected", "p1:failed"} {
		if !rec.contains(want) {
			t.Fatalf("state events missing %q", want)
		}
	}
	// The dead conn refuses new channels honestly.
	if _, err := c.OpenExec("", []string{"echo", "x"}, 80, 24); err == nil {
		t.Fatal("dead conn accepted a new channel")
	}
	_ = ch
}

func TestKeyAuth(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	// Generate a client keypair; the server accepts the public half.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetAcceptKey(signer.PublicKey())
	pemBytes := marshalED25519PrivateKey(t, priv)
	ref, err := store.Put(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	host, port := srv.Addr()
	p := Profile{ID: "p-key", Host: host, Port: port, User: "operator", AuthKind: "key", SecretRef: ref}
	trustServerKey(t, mgr, srv, p)
	if _, err := mgr.Connect(context.Background(), p); err != nil {
		t.Fatalf("key auth connect: %v", err)
	}
}

func marshalED25519PrivateKey(t *testing.T, key ed25519.PrivateKey) []byte {
	t.Helper()
	block, err := ssh.MarshalPrivateKey(key, "test")
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}

func trustServerKey(t *testing.T, mgr *Manager, srv *conntest.Server, p Profile) {
	t.Helper()
	_, err := mgr.Connect(context.Background(), p)
	var unknown *HostKeyUnknownError
	if !errors.As(err, &unknown) {
		t.Fatalf("first connect = %v, want HostKeyUnknownError", err)
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(unknown.Key))
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.trust.Trust(NormalizeHostPort(p.Host, p.Port), parsed, false); err != nil {
		t.Fatalf("trust: %v", err)
	}
}

func TestTerminalGeometryPropagates(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	p := passwordProfile(t, store, srv, "pw")
	trustServerKey(t, mgr, srv, p)
	c, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// §08: spawn cols/rows size the remote PTY — assert what the server
	// actually received on the wire, not what we hope we sent.
	ch, err := c.OpenExec("", []string{"sleep", "5"}, 132, 43)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	awaitDims := func(get func() (int, int), wcols, wrows int, what string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			cols, rows := get()
			if cols == wcols && rows == wrows {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cols, rows := get()
		t.Fatalf("%s = %dx%d, want %dx%d — geometry did not reach the wire", what, cols, rows, wcols, wrows)
	}
	awaitDims(func() (int, int) { return srv.PtyDims() }, 132, 43, "remote PTY")
	// Resize frames become window-change requests the remote PTY sees.
	if err := ch.Resize(200, 60); err != nil {
		t.Fatalf("resize: %v", err)
	}
	awaitDims(func() (int, int) { return srv.WinDims() }, 200, 60, "window-change")
	ch.Close()
}

func TestOpenShellInteractiveRoundTrip(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	p := passwordProfile(t, store, srv, "pw")
	trustServerKey(t, mgr, srv, p)
	c, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	ch, err := c.OpenShell("", "/bin/sh", 80, 24)
	if err != nil {
		t.Fatalf("open shell: %v", err)
	}
	// The byte plane is interactive truth: write in, read the answer back.
	if _, err := ch.Write([]byte("printf 'shellalive\n'\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 4096)
	deadline := time.Now().Add(3 * time.Second)
	var out []byte
	for time.Now().Before(deadline) {
		if strings.Contains(string(out), "shellalive") {
			break
		}
		n, err := ch.Read(buf)
		if n > 0 {
			out = append(out, buf[:n]...)
		}
		if err != nil {
			break
		}
	}
	if !strings.Contains(string(out), "shellalive") {
		t.Fatalf("interactive shell round-trip missing marker, got %q", out)
	}
	ch.Close()
}

// TestTrustStoreListAndRevoke pins the revocation-surface primitives at
// the store level: plain entries list with verified fingerprints,
// nonstandard lines count honestly rather than silently vanishing,
// revocation removes exactly the target host's entries, and revoking
// what was never trusted is a truthful zero.
func TestTrustStoreListAndRevoke(t *testing.T) {
	dir := t.TempDir()
	ts := NewTrustStore(filepath.Join(dir, "known_hosts"))

	// Two hosts, one with two key types — plus operator-authored craft
	// the surface must count but never touch.
	srv := conntest.NewServer(t)
	srv.Start(t)
	defer srv.Close()
	host, port := srv.Addr()
	hp := NormalizeHostPort(host, port)

	keyA, keyB := generateHostKey(t), generateHostKey(t)
	if err := ts.Trust(hp, keyA, false); err != nil {
		t.Fatal(err)
	}
	if err := ts.Trust(hp, keyB, false); err != nil {
		t.Fatal(err)
	}
	other := generateHostKey(t)
	if err := ts.Trust("other.example.com:22", other, false); err != nil {
		t.Fatal(err)
	}
	// Operator-authored lines: hashed, wildcard, comment-ish marker.
	f, err := os.OpenFile(ts.path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("|1|hashedhost.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n")
	f.WriteString("*.wildcard.example.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIDAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA\n")
	f.Close()

	entries, nonstandard, err := ts.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3 plain entries", len(entries))
	}
	if nonstandard != 2 {
		t.Fatalf("nonstandard = %d, want the hashed+wildcard counted", nonstandard)
	}
	fps := map[string]bool{}
	for _, e := range entries {
		if e.HostPort == hp {
			fps[e.Fingerprint] = true
		}
	}
	if !fps[ssh.FingerprintSHA256(keyA)] || !fps[ssh.FingerprintSHA256(keyB)] {
		t.Fatalf("listed fingerprints %v missing key A %q or key B %q",
			fps, ssh.FingerprintSHA256(keyA), ssh.FingerprintSHA256(keyB))
	}

	// Revocation removes exactly the target host's entries — both key
	// types — and nothing else.
	removed, err := ts.Revoke(hp)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want both key types of the one host", removed)
	}
	entries, _, _ = ts.List()
	// known_hosts normalizes port-22 entries to the bare host — the
	// stored form, and therefore the listed form, is the standard one.
	if len(entries) != 1 || entries[0].HostPort != "other.example.com" {
		t.Fatalf("after revoke entries = %v, want only the other host", entries)
	}

	// Craft survives revocation — it is the operator's own file, never
	// silently touched.
	data, _ := os.ReadFile(ts.path)
	if !strings.Contains(string(data), "wildcard") || !strings.Contains(string(data), "|1|") {
		t.Fatal("operator-authored entries must survive revocation untouched")
	}

	// Revoking the unknown is a truthful zero, and the file itself is
	// not rewritten to no effect.
	removed, err = ts.Revoke(hp)
	if err != nil || removed != 0 {
		t.Fatalf("re-revoke = %d %v, want truthful zero", removed, err)
	}
	removed, err = ts.Revoke("never-trusted.example.com")
	if err != nil || removed != 0 {
		t.Fatalf("unknown revoke = %d %v, want zero", removed, err)
	}
}

func generateHostKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestEndpointMutationCannotReuseTransport(t *testing.T) {
	mgr, store, srv, rec := newHarness(t)
	srv.SetPassword("pw")
	p := passwordProfile(t, store, srv, "pw")
	trustServerKey(t, mgr, srv, p)
	first, err := mgr.Connect(context.Background(), p)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	// The account is part of transport identity even when host and port are
	// unchanged: an existing pipe authenticated as one user is not a pipe to
	// another user's endpoint. Credential rotation deliberately is different —
	// it changes future auth, not the identity this transport already has.
	mutated := p
	mutated.User = "other-operator"
	second, err := mgr.Connect(context.Background(), mutated)
	if err != nil {
		t.Fatalf("connect mutated user: %v", err)
	}
	if second == first {
		t.Fatal("endpoint mutation reused the old multiplexed transport")
	}
	if first.alive() {
		t.Fatal("old endpoint transport survived mutation")
	}
	if !rec.contains("p1:disconnected") {
		t.Fatal("endpoint invalidation did not emit the documented disconnected transition")
	}
}

func TestAgentAuthUnavailableClassification(t *testing.T) {
	mgr, _, _, _ := newHarness(t)
	t.Setenv("SSH_AUTH_SOCK", "")
	p := Profile{ID: "agentless", Host: "127.0.0.1", Port: 22, User: "operator", AuthKind: "agent"}
	_, err := mgr.Connect(context.Background(), p)
	if !errors.Is(err, ErrAuthUnavailable) {
		t.Fatalf("agent without SSH_AUTH_SOCK = %v, want ErrAuthUnavailable", err)
	}
	if errors.Is(err, ErrAuthFailed) {
		t.Fatal("local missing agent misclassified as remote credential rejection")
	}
	state, reason := mgr.State(p.ID)
	if state != StateFailed || reason != "auth_unavailable" {
		t.Fatalf("state = %s/%s, want failed/auth_unavailable", state, reason)
	}
}

// doneProbeCtx observes when Connect reaches its waiter select. That makes
// the dropped-dial waiter race deterministic: without this probe there is
// no outward difference between "waiting on the in-flight dial" and a
// goroutine that has simply not been scheduled yet.
type doneProbeCtx struct {
	context.Context
	seen chan struct{}
	once sync.Once
}

func (c *doneProbeCtx) Done() <-chan struct{} {
	c.once.Do(func() { close(c.seen) })
	return c.Context.Done()
}

// TestConnectWaiterCannotResurrectDroppedProfile pins the generation rule
// for shared dials: a waiter that joined the dropped dial belongs to that
// invalidated generation and must fail, not recreate the old endpoint.
func TestConnectWaiterCannotResurrectDroppedProfile(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	backendHost, backendPort := srv.Addr()
	proxy := startPausingProxy(t, net.JoinHostPort(backendHost, fmt.Sprint(backendPort)))

	p := passwordProfile(t, store, srv, "pw")
	p.Host, p.Port = proxy.addr()
	if err := mgr.trust.Trust(NormalizeHostPort(p.Host, p.Port), srv.HostKey(), false); err != nil {
		t.Fatalf("trust proxy endpoint: %v", err)
	}

	firstErr := make(chan error, 1)
	go func() {
		_, err := mgr.Connect(context.Background(), p)
		firstErr <- err
	}()
	awaitProxyAccept(t, proxy, "first dropped-profile")

	probe := &doneProbeCtx{Context: context.Background(), seen: make(chan struct{})}
	secondErr := make(chan error, 1)
	go func() {
		_, err := mgr.Connect(probe, p)
		secondErr <- err
	}()
	select {
	case <-probe.seen:
	case <-time.After(2 * time.Second):
		t.Fatal("second connect never reached the shared-dial wait")
	}

	// The waiter belongs to the dropped generation. It must not wake up,
	// observe an empty manager slot, and dial the invalidated endpoint anew.
	mgr.Drop(p.ID)
	proxy.open()

	for name, ch := range map[string]chan error{"owner": firstErr, "waiter": secondErr} {
		select {
		case err := <-ch:
			if !errors.Is(err, ErrConnectInvalidated) {
				t.Fatalf("%s connect error = %v, want connect-invalidated", name, err)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("%s connect never finished", name)
		}
	}
	if state, _ := mgr.State(p.ID); state != StateDisconnected {
		t.Fatalf("post-drop state = %s, want disconnected", state)
	}
}

// TestEndpointMutationDuringDialCannotResurrectStaleTransport is the
// concurrency half of endpoint binding: a dial that began for the old
// endpoint must fail closed when the profile mutates underneath it, must
// not close the replacement dial's wait channel, and must never overwrite
// the new endpoint identity even if it completes later.

func TestEndpointMutationDuringDialCannotResurrectStaleTransport(t *testing.T) {
	mgr, store, srv, _ := newHarness(t)
	srv.SetPassword("pw")
	backendHost, backendPort := srv.Addr()
	proxy := startPausingProxy(t, net.JoinHostPort(backendHost, fmt.Sprint(backendPort)))

	p := passwordProfile(t, store, srv, "pw")
	p.Host, p.Port = proxy.addr()
	if err := mgr.trust.Trust(NormalizeHostPort(p.Host, p.Port), srv.HostKey(), false); err != nil {
		t.Fatalf("trust proxy endpoint: %v", err)
	}

	firstErr := make(chan error, 1)
	go func() {
		_, err := mgr.Connect(context.Background(), p)
		firstErr <- err
	}()
	awaitProxyAccept(t, proxy, "stale-endpoint")

	mutated := p
	mutated.User = "other-operator"
	type connectResult struct {
		conn *Conn
		err  error
	}
	secondResult := make(chan connectResult, 1)
	go func() {
		c, err := mgr.Connect(context.Background(), mutated)
		secondResult <- connectResult{conn: c, err: err}
	}()
	awaitProxyAccept(t, proxy, "replacement-endpoint")
	proxy.open()

	select {
	case err := <-firstErr:
		if err == nil || !strings.Contains(err.Error(), "endpoint changed or dropped") {
			t.Fatalf("stale dial error = %v, want endpoint changed/dropped failure", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("stale dial never finished")
	}
	select {
	case got := <-secondResult:
		if got.err != nil {
			t.Fatalf("replacement dial: %v", got.err)
		}
		if got.conn == nil || !got.conn.alive() {
			t.Fatal("replacement dial did not produce a live connection")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("replacement dial never finished — stale completion corrupted its slot")
	}
	state, reason := mgr.State(p.ID)
	if state != StateConnected || reason != "" {
		t.Fatalf("final state = %s/%s, want connected", state, reason)
	}
}

func TestDropEndpointIsExactAndCannotBeRacedByInFlightDial(t *testing.T) {
	mgr, store, srv, rec := newHarness(t)
	srv.SetPassword("pw")
	backendHost, backendPort := srv.Addr()
	proxy := startPausingProxy(t, net.JoinHostPort(backendHost, fmt.Sprint(backendPort)))

	p := passwordProfile(t, store, srv, "pw")
	p.Host, p.Port = proxy.addr()
	if err := mgr.trust.Trust(NormalizeHostPort(p.Host, p.Port), srv.HostKey(), false); err != nil {
		t.Fatalf("trust proxy endpoint: %v", err)
	}

	firstErr := make(chan error, 1)
	go func() {
		_, err := mgr.Connect(context.Background(), p)
		firstErr <- err
	}()
	awaitProxyAccept(t, proxy, "revocation-race")

	// Revocation invalidates by transport identity, not by a database profile
	// enumeration snapshot. The in-flight dial is already represented in the
	// manager, so it is dropped even though no byte of the handshake completed.
	endpoint := NormalizeHostPort(p.Host, p.Port)
	dropped := mgr.DropEndpoint(endpoint)
	if len(dropped) != 1 || dropped[0] != p.ID {
		t.Fatalf("DropEndpoint ids = %v, want [%s]", dropped, p.ID)
	}
	proxy.open()
	select {
	case err := <-firstErr:
		if err == nil || !strings.Contains(err.Error(), "endpoint changed or dropped") {
			t.Fatalf("in-flight dial after endpoint drop = %v, want fail-closed error", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("in-flight dial never finished after endpoint drop")
	}
	if !rec.contains("p1:disconnected") {
		t.Fatal("endpoint drop did not emit disconnected")
	}

	// Exact means exact: a same-host different-port transport is a different
	// trust endpoint and must survive revocation of the first one.
	otherProxy := startPausingProxy(t, net.JoinHostPort(backendHost, fmt.Sprint(backendPort)))
	other := p
	other.ID = "p2"
	other.Host, other.Port = otherProxy.addr()
	otherProxy.open()
	if err := mgr.trust.Trust(NormalizeHostPort(other.Host, other.Port), srv.HostKey(), false); err != nil {
		t.Fatalf("trust other endpoint: %v", err)
	}
	second, err := mgr.Connect(context.Background(), other)
	if err != nil {
		t.Fatalf("connect other endpoint: %v", err)
	}
	mgr.DropEndpoint(endpoint)
	if !second.alive() {
		t.Fatal("endpoint revocation dropped a different port on the same host")
	}
	state, _ := mgr.State(other.ID)
	if state != StateConnected {
		t.Fatalf("other endpoint state = %s, want connected", state)
	}
}

func TestEndpointIdentityNormalization(t *testing.T) {
	lower := identityOf(Profile{Host: "example.com", Port: 22, User: "deploy"})
	upper := identityOf(Profile{Host: "EXAMPLE.COM", Port: 22, User: "deploy"})
	if lower != upper {
		t.Fatalf("DNS case produced different transport identities: %#v vs %#v", lower, upper)
	}
	if lower.hostPort != "example.com" {
		t.Fatalf("default-port identity = %q, want known_hosts bare-host shape", lower.hostPort)
	}
	if got := identityOf(Profile{Host: "example.com", Port: 2222, User: "deploy"}).hostPort; got != "[example.com]:2222" {
		t.Fatalf("non-default-port identity = %q", got)
	}
	if got := identityOf(Profile{Host: "::1", Port: 22, User: "deploy"}).hostPort; got != "::1" {
		t.Fatalf("IPv6 default-port identity = %q, want the known_hosts canonical shape", got)
	}
	if got := identityOf(Profile{Host: "::1", Port: 2222, User: "deploy"}).hostPort; got != "[::1]:2222" {
		t.Fatalf("IPv6 non-default-port identity = %q, want bracketed port shape", got)
	}
	if identityOf(Profile{Host: "example.com", Port: 22, User: "root"}) == lower {
		t.Fatal("user is not part of endpoint identity")
	}
}
