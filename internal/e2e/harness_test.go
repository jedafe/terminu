//go:build linux

// End-to-end integration: central server + real enrollment exchange +
// real machine channel + node control daemon with an in-process PTY host
// through the genuine rendezvous IPC. Nothing in the machine protocol is
// mocked — TLS is pin-mode against the test server's real certificate.
package e2e

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/binding"
	"github.com/jedafe/terminu/internal/node/enroll"
	"github.com/jedafe/terminu/internal/node/nclient"
	"github.com/jedafe/terminu/internal/node/nctrl"
	"github.com/jedafe/terminu/internal/node/nodecfg"
	"github.com/jedafe/terminu/internal/node/ptyhost"
	"github.com/jedafe/terminu/internal/nodecentral"
	"github.com/jedafe/terminu/internal/registry"
	"github.com/jedafe/terminu/internal/server"
	"github.com/jedafe/terminu/internal/session"
)

// centralRig is one running central server with operator auth.
type centralRig struct {
	t      *testing.T
	srv    *httptest.Server
	db     *sql.DB
	q      *gen.Queries
	nodes  *nodecentral.Manager
	cookie string
}

func startCentral(t *testing.T) *centralRig {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	q := gen.New(d)
	if _, err := q.CreateUser(ctx, gen.CreateUserParams{
		Username: "operator", PasswordHash: auth.HashPassword("operator-pass"), Role: "operator",
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	bus := session.NewEventBus()
	cfg := &config.Config{
		DataDir: dir, LocalTargetMode: "container",
		SessionBufferKB: 256, QuiescenceMS: 80, ScanBottomRows: 12, MaxSessions: 16,
		InsertText:                "on",
		InsertAgentComposer:       "on",
		NodeClassifyTimeoutMS:     3000,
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
	smgr := session.NewManager(cfg, q, bus)
	t.Cleanup(smgr.CloseAll)
	authSvc := auth.New(q, "test-session-secret")
	br := broker.New(q)
	reg := registry.New(q, cfg.DataDir, cfg.HostPlacement())
	s := server.New(cfg, q, authSvc, br, smgr, bus, reg)
	nodes := nodecentral.New(cfg, q, d)
	s.SetNodes(nodes)
	t.Cleanup(nodes.Close)

	ts := httptest.NewTLSServer(s.Handler())
	t.Cleanup(ts.Close)
	cfg.PublicURL = ts.URL // enrollment bundles carry this exact authority

	res, err := ts.Client().Post(ts.URL+"/api/auth/login", "application/json",
		strings.NewReader(`{"username":"operator","password":"operator-pass"}`))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	res.Body.Close()
	var cookie string
	for _, ck := range res.Cookies() {
		if ck.Name == auth.CookieName {
			cookie = ck.Name + "=" + ck.Value
		}
	}
	if cookie == "" {
		t.Fatal("no session cookie")
	}
	return &centralRig{t: t, srv: ts, db: d, q: q, nodes: nodes, cookie: cookie}
}

// do performs one authenticated operator API call.
func (r *centralRig) do(method, path, body string) (int, map[string]any) {
	r.t.Helper()
	req, err := http.NewRequest(method, r.srv.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatalf("request: %v", err)
	}
	req.Header.Set("Cookie", r.cookie)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := r.srv.Client().Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	// the standard envelope wraps success payloads in data — unwrap so
	// tests read the payload shape directly
	if d, ok := out["data"].(map[string]any); ok {
		return res.StatusCode, d
	}
	return res.StatusCode, out
}

// pinOf computes the test server certificate's SPKI SHA256.
func (r *centralRig) pinOf() string {
	cert, err := x509.ParseCertificate(r.srv.TLS.Certificates[0].Certificate[0])
	if err != nil {
		r.t.Fatalf("parse test cert: %v", err)
	}
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// createEnrollment mints one enrollment through the operator API and
// returns the bundle text exactly as an operator would paste it.
func (r *centralRig) createEnrollment() string {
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

// wsURL rewrites the central http URL into its wss form.

// revokeEnrollment revokes one enrollment centrally — oracle tests use
// it to probe state-disclosure ordering honestly.
func (r *centralRig) revokeEnrollment(enrollmentID string) error {
	_, err := r.q.RevokeNodeEnrollment(context.Background(), enrollmentID)
	return err
}

func wsURL(httpURL, path string) string {
	return "wss" + strings.TrimPrefix(httpURL, "https") + path
}

// waitFor polls cond until it holds or the deadline passes — integration
// truth is asynchronous; never fixed sleeps.
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// --- node side ---

type nodeRig struct {
	t       *testing.T
	dir     string
	cfg     nodecfg.Config
	store   *binding.Store
	nodeID  string
	cancel  context.CancelFunc
	done    chan error
	ctl     *nctrl.Control
	hosts   *[]*ptyhost.Host
	central *binding.Central
	keys    *binding.Keys
}

func startNode(t *testing.T, bundleText string) *nodeRig {
	t.Helper()
	return startNodeGen(t, bundleText, "")
}

// startNodeGen starts the node with an optional build-generation override —
// the upgrade simulation needs deterministic generation identity rather
// than the shared test binary's measurement, because every control in one
// test binary would otherwise measure the same generation.
func startNodeGen(t *testing.T, bundleText, generation string) *nodeRig {
	t.Helper()
	dir := t.TempDir()
	cfg := nodecfg.Defaults()
	cfg.StateDir = dir
	cfg.ReconnectInitialMS = 50
	cfg.ReconnectMaxS = 1
	cfg.ControlKeepaliveS = 1
	cfg.HandshakeTimeoutS = 5

	bundle, err := enroll.Decode(bundleText, 64*1024)
	if err != nil {
		t.Fatalf("bundle decode: %v", err)
	}
	store, err := binding.Open(cfg.StateDir)
	if err != nil {
		t.Fatalf("binding open: %v", err)
	}
	lock, err := store.Lock()
	if err != nil {
		t.Fatalf("binding lock: %v", err)
	}
	t.Cleanup(func() { lock.Close() })

	// real enrollment exchange — key staging, transcript signature,
	// atomic commit; nothing mocked
	_, priv, err := store.StageEnrollmentKey(binding.EnrollmentCandidate{
		EnrollmentID: bundle.EnrollmentID,
		NodeID:       bundle.NodeID,
		CentralURL:   bundle.CentralURL,
		TLSMode:      bundle.TLS.Mode,
		TLSCAPEM:     bundle.TLS.CAPEM,
		TLSSPKI:      bundle.TLS.SPKISHA256,
	})
	if err != nil {
		t.Fatalf("stage key: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := nclient.Enroll(ctx, bundle, priv, nclient.BuildFacts{
		Version: "test", GOOS: "linux", GOARCH: "amd64",
	}, 10*time.Second, 64*1024)
	if err != nil {
		t.Fatalf("enroll exchange: %v", err)
	}
	if err := store.SaveCentral(&binding.Central{
		V: 1, NodeID: resp.NodeID,
		CentralURL: bundle.CentralURL, ControlPath: resp.ControlPath,
		RegisteredAt: resp.RegisteredAt,
		TLSMode:      bundle.TLS.Mode, TLSSPKI: bundle.TLS.SPKISHA256,
		KeyVersion: 1,
	}); err != nil {
		t.Fatalf("save central: %v", err)
	}
	if err := store.PromoteStagedKey(); err != nil {
		t.Fatalf("promote key: %v", err)
	}

	central, _ := store.LoadCentral()
	keys, _ := store.LoadKeys()
	level := slog.LevelError
	if os.Getenv("E2E_DEBUG") != "" {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	var hosts []*ptyhost.Host
	rig := &nodeRig{t: t, dir: dir, cfg: cfg, store: store, nodeID: resp.NodeID,
		hosts: &hosts, central: central, keys: keys}
	ctl, err := newTestControl(cfg, central, keys, log, &hosts)
	if err != nil {
		t.Fatalf("control construct: %v", err)
	}
	if generation != "" {
		ctl.SetGenerationForTest(generation)
	}
	rig.ctl = ctl
	cctx, ccancel := context.WithCancel(context.Background())
	rig.cancel = ccancel
	rig.done = make(chan error, 1)
	go func() { rig.done <- ctl.Run(cctx) }()
	// host cleanup precedes tempdir deletion — zombie PTYs/goroutines
	// must never leak into the shared test binary across the matrix
	t.Cleanup(func() {
		ccancel()
		ctl.Shutdown()
		select {
		case <-rig.done:
		case <-time.After(5 * time.Second):
		}
		for _, h := range hosts {
			h.StopForTest()
		}
	})
	return rig
}
