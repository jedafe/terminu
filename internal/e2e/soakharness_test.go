// Ref: .teos/roadmaps/ROADMAP-V1.md task 7.09 — multi-node soak.
// The soak harness differs from the base harness in one structural way:
// the central endpoint is STABLE across restarts, because enrolled nodes
// carry their central URL durably. A byte-level TCP proxy provides the
// stable address — TLS passes through end-to-end so pin validation is
// genuinely exercised — and a fixed self-signed certificate gives the
// restarted central the same TLS identity, exactly as a real deployment
// restart preserves its certificate files.
package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/registry"
	"github.com/jedafe/terminu/internal/server"
	"github.com/jedafe/terminu/internal/session"
)

// tcpProxy is a byte-forwarding listener with a swappable backend target
// and a partition switch. It never terminates TLS — bytes pass through
// untouched, so end-to-end pin validation is honestly exercised. A
// partition refuses new connections and drops existing ones; healing
// resumes forwarding to the current target.
type tcpProxy struct {
	ln net.Listener

	mu          sync.Mutex
	target      string
	partitioned bool
	conns       map[net.Conn]bool
}

func startProxy(t *testing.T, target string) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &tcpProxy{ln: ln, target: target, conns: map[net.Conn]bool{}}
	go p.acceptLoop()
	t.Cleanup(func() {
		ln.Close()
		p.mu.Lock()
		for c := range p.conns {
			c.Close()
		}
		p.mu.Unlock()
	})
	return p
}

func (p *tcpProxy) addr() string { return p.ln.Addr().String() }

func (p *tcpProxy) acceptLoop() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.partitioned {
			p.mu.Unlock()
			c.Close()
			continue
		}
		target := p.target
		p.conns[c] = true
		p.mu.Unlock()
		go p.forward(c, target)
	}
}

func (p *tcpProxy) forward(client net.Conn, target string) {
	backend, err := net.DialTimeout("tcp", target, 5*time.Second)
	if err != nil {
		client.Close()
		p.drop(client)
		return
	}
	p.mu.Lock()
	p.conns[backend] = true
	p.mu.Unlock()
	defer func() {
		p.drop(client)
		p.drop(backend)
	}()
	done := make(chan bool, 2)
	cp := func(dst, src net.Conn) {
		io.Copy(dst, src)
		dst.Close()
		src.Close()
		done <- true
	}
	go cp(backend, client)
	go cp(client, backend)
	<-done
}

func (p *tcpProxy) drop(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	c.Close()
}

// retarget swaps the backend address — the central-restart primitive.
func (p *tcpProxy) retarget(target string) {
	p.mu.Lock()
	p.target = target
	p.mu.Unlock()
}

// partition severs every existing proxied connection and refuses new
// ones — the network-partition primitive.
func (p *tcpProxy) partition() {
	p.mu.Lock()
	p.partitioned = true
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// heal restores forwarding — the partition-recovery primitive.
func (p *tcpProxy) heal() {
	p.mu.Lock()
	p.partitioned = false
	p.mu.Unlock()
}

// soakCentral is a restartable central: the full server stack can be
// torn down and reconstructed against the same data directory, exactly
// as a process restart behaves. The TLS certificate is generated once
// and reused — a real restart preserves its certificate files, and pin-
// enrolled nodes must keep trusting the same identity.
type soakCentral struct {
	t      *testing.T
	dir    string
	cfg    *config.Config
	proxy  *tcpProxy
	cert   tls.Certificate
	cookie string

	mu      sync.Mutex
	srv     *httptest.Server
	db      io.Closer
	q       *gen.Queries
	nodes   *nodecentral.Manager
	closers []func()
}

// testCert generates a self-signed certificate for 127.0.0.1 — the
// stable TLS identity across central restarts.
func testCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("key gen: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "terminu-soak-central"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("cert create: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        nil,
	}
}

// buildServer constructs the full central stack against the rig's data
// directory — used for both initial start and restart, so the two paths
// can never drift apart.
func (r *soakCentral) buildServer() {
	ctx := context.Background()
	d, err := db.Open(ctx, r.dir+"/t.db")
	if err != nil {
		r.t.Fatalf("db: %v", err)
	}
	q := gen.New(d)
	bus := session.NewEventBus()
	smgr := session.NewManager(r.cfg, q, bus)
	authSvc := auth.New(q, "test-session-secret")
	br := broker.New(q)
	reg := registry.New(q, r.cfg.DataDir, r.cfg.HostPlacement())
	s := server.New(r.cfg, q, authSvc, br, smgr, bus, reg)
	nodes := nodecentral.New(r.cfg, q, d)
	s.SetNodes(nodes)

	ts := httptest.NewUnstartedServer(s.Handler())
	ts.TLS = &tls.Config{Certificates: []tls.Certificate{r.cert}}
	ts.StartTLS()

	r.db = d
	r.q = q
	r.nodes = nodes
	r.srv = ts
	r.closers = []func(){
		func() { nodes.Close() },
		func() { smgr.CloseAll() },
		func() { ts.Close() },
		func() { d.Close() },
	}
	r.proxy.retarget(strings.TrimPrefix(ts.URL, "https://"))
}

func startSoakCentral(t *testing.T) *soakCentral {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 256, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 16,
		InsertText:                "on",
		InsertAgentComposer:       "on",
		NodeEnrollTTLSec:          900,
		NodeEnrollMaxTTLSec:       86400,
		NodeEnrollAttemptsPerMin:  100,
		NodeHandshakeTimeoutSec:   5,
		NodeControlKeepaliveSec:   1,
		NodeOutputCreditKB:        256,
		NodeInputWindowFrames:     64,
		NodeProbeMaxInFlight:      8,
		NodeInventoryMaxKB:        256,
		NodeControlMaxFrameKB:     256,
		NodeSnapshotMaxKB:         256,
		NodeUnknownGraceSec:       2,
		NodeChannelReplacePerMin:  100,
		NodeMachineHalfOpenPerMin: 100,
		NodeMachineHalfOpenMax:    64,
		NodeEnrollExchangeMaxKB:   64,
		NodeEnrollBundleMaxKB:     64,
	}
	cert := testCert(t)

	r := &soakCentral{t: t, dir: dir, cfg: cfg, cert: cert}
	// the proxy starts with a dead target — retargeted as soon as the
	// first server instance exists
	r.proxy = startProxy(t, "127.0.0.1:1")
	r.buildServer()

	// the stable endpoint: enrollments and nodes see only the proxy URL
	cfg.PublicURL = "https://" + r.proxy.addr()

	ctx := context.Background()
	if _, err := r.q.CreateUser(ctx, gen.CreateUserParams{
		Username: "operator", PasswordHash: auth.HashPassword("operator-pass"), Role: "operator",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}

	client := r.srv.Client()
	res, err := client.Post(r.srv.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"operator","password":"operator-pass"}`))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	res.Body.Close()
	for _, ck := range res.Cookies() {
		if ck.Name == auth.CookieName {
			r.cookie = ck.Name + "=" + ck.Value
		}
	}
	if r.cookie == "" {
		t.Fatal("no session cookie")
	}
	return r
}

// restart performs the honest central-process restart: everything
// in-memory dies, the database closes and reopens on the same files,
// and the new instance serves the same TLS identity behind the same
// stable proxy address.
func (r *soakCentral) restart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, closeFn := range r.closers {
		closeFn()
	}
	r.buildServer()
}

// do performs an authenticated operator call directly against the
// current server instance — operator traffic need not cross the proxy.
func (r *soakCentral) do(method, path, body string) (int, map[string]any) {
	r.mu.Lock()
	srv := r.srv
	r.mu.Unlock()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	if reader == nil {
		reader = strings.NewReader("")
	}
	req, err := http.NewRequest(method, srv.URL+path, reader)
	if err != nil {
		r.t.Fatalf("request: %v", err)
	}
	req.Header.Set("Cookie", r.cookie)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(res.Body).Decode(&out)
	// the api-response-format envelope: {data} on success, {error} on
	// failure — callers expect the unwrapped payload either way
	if data, ok := out["data"].(map[string]any); ok {
		return res.StatusCode, data
	}
	return res.StatusCode, out
}

func (r *soakCentral) pinOf() string {
	cert, err := x509.ParseCertificate(r.cert.Certificate[0])
	if err != nil {
		r.t.Fatalf("parse cert: %v", err)
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func (r *soakCentral) createEnrollment() string {
	r.t.Helper()
	body := fmt.Sprintf(`{"delivery":"manual","tls":{"mode":"pin","spki_sha256":%q}}`,
		r.pinOf())
	code, out := r.do("POST", "/api/nodes/enrollments", body)
	if code != 201 {
		r.t.Fatalf("enrollment create: status %d — %v", code, out)
	}
	bundle, _ := out["bundle"].(string)
	if bundle == "" {
		r.t.Fatalf("enrollment response missing bundle: %v", out)
	}
	return bundle
}
