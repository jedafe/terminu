package nodecentral

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"github.com/jedafe/terminu/internal/broker"
	"os"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/config"
	"github.com/jedafe/terminu/internal/db"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/enroll"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

func testManager(t *testing.T) (*Manager, *gen.Queries) {
	t.Helper()
	os.Setenv("TU_SESSION_SECRET", "test")
	defer os.Unsetenv("TU_SESSION_SECRET")
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	cfg.PublicURL = "https://shell.example.com"
	d, err := db.Open(context.Background(), t.TempDir()+"/test.db")
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	q := gen.New(d)
	m := New(cfg, q, d)
	m.SetBroker(broker.New(q))
	return m, q
}

func mintAndBuildRequest(t *testing.T, m *Manager) (*enroll.Bundle, *enroll.Request, ed25519.PrivateKey) {
	t.Helper()
	text, bundle, err := m.MintEnrollment(context.Background(), 900, enroll.TLSTrust{Mode: "webpki"}, "tester")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	decoded, err := enroll.Decode(text, 0)
	if err != nil {
		t.Fatalf("minted bundle undecodable: %v", err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	pubB64 := base64.RawURLEncoding.EncodeToString(pub)
	transcript := ncontrol.EnrollTranscript(decoded.EnrollmentID, decoded.NodeID, pubB64, 1)
	sig := ed25519.Sign(priv, transcript)
	req := &enroll.Request{
		V:            1,
		EnrollmentID: decoded.EnrollmentID,
		NodeID:       decoded.NodeID,
		Secret:       decoded.Secret,
		PublicKey:    pubB64,
		KeyVersion:   1,
		KeySignature: base64.RawURLEncoding.EncodeToString(sig),
	}
	req.ControlProtocol.Min = 1
	req.ControlProtocol.Max = 1
	req.HostProtocol.Min = 1
	req.HostProtocol.Max = 1
	req.Build.Version = "v1.0.0"
	req.Host.Hostname = "testhost"
	_ = bundle
	return decoded, req, priv
}

func TestEnrollmentHappyPath(t *testing.T) {
	m, q := testManager(t)
	_, req, _ := mintAndBuildRequest(t, m)
	resp, err := m.ConsumeEnrollment(context.Background(), req)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	if resp.NodeID != req.NodeID || resp.ControlPath != "/ws/node-control" {
		t.Fatalf("bad response: %+v", resp)
	}
	node, err := q.GetNode(context.Background(), req.NodeID)
	if err != nil {
		t.Fatalf("node row missing: %v", err)
	}
	if node.KeyVersion != 1 || node.Hostname != "testhost" {
		t.Fatalf("node row wrong: %+v", node)
	}
	enr, _ := q.GetNodeEnrollment(context.Background(), req.EnrollmentID)
	if !enr.ConsumedAt.Valid {
		t.Fatal("enrollment not marked consumed")
	}
	if enr.ConsumedPublicKey.String != req.PublicKey {
		t.Fatal("consumed key not recorded")
	}
	// idempotent same-key retry answers with the same truth
	resp2, err := m.ConsumeEnrollment(context.Background(), req)
	if err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	if resp2.NodeID != resp.NodeID {
		t.Fatal("retry diverged")
	}
}

func TestEnrollmentRejections(t *testing.T) {
	m, _ := testManager(t)
	_, req, _ := mintAndBuildRequest(t, m)

	// bad secret
	bad := *req
	bad.Secret = base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	if _, err := m.ConsumeEnrollment(context.Background(), &bad); err != ErrBadSecret {
		t.Fatalf("bad secret: %v", err)
	}
	// bad signature
	bad2 := *req
	bad2.KeySignature = base64.RawURLEncoding.EncodeToString(make([]byte, 64))
	if _, err := m.ConsumeEnrollment(context.Background(), &bad2); err != ErrBadSignature {
		t.Fatalf("bad sig: %v", err)
	}
	// unknown enrollment
	bad3 := *req
	bad3.EnrollmentID = "e_0000000000000000"
	if _, err := m.ConsumeEnrollment(context.Background(), &bad3); err != ErrEnrollmentUnknown {
		t.Fatalf("unknown: %v", err)
	}
	// protocol incompatible
	bad4 := *req
	bad4.ControlProtocol.Min = 99
	bad4.ControlProtocol.Max = 99
	if _, err := m.ConsumeEnrollment(context.Background(), &bad4); err != ErrProtocolIncompat {
		t.Fatalf("incompatible: %v", err)
	}
	// expired enrollment
	_, req5, _ := mintAndBuildRequest(t, m)
	m.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	if _, err := m.ConsumeEnrollment(context.Background(), req5); err != ErrEnrollmentExpired {
		t.Fatalf("expired: %v", err)
	}
}

func TestConsumedDifferentKeyRejected(t *testing.T) {
	m, _ := testManager(t)
	_, req, _ := mintAndBuildRequest(t, m)
	if _, err := m.ConsumeEnrollment(context.Background(), req); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	// different key on the consumed enrollment is generic unauthorized
	pub2, _, _ := ed25519.GenerateKey(rand.Reader)
	bad := *req
	bad.PublicKey = base64.RawURLEncoding.EncodeToString(pub2)
	bad.KeySignature = base64.RawURLEncoding.EncodeToString(make([]byte, 64))
	if _, err := m.ConsumeEnrollment(context.Background(), &bad); err == nil {
		t.Fatal("different-key reuse accepted")
	}
}

// --- channel replacement audit (§09 node.channel_replace) -------------

func TestChannelReplaceAudited(t *testing.T) {
	m, q := testManager(t)
	first := &channel{m: m, ws: &fakeWS{}, closed: make(chan struct{}), nodeID: "n_rep", connID: "conn-old", instance: "inst-old"}
	if err := m.activation(first); err != nil {
		t.Fatalf("first activation: %v", err)
	}
	second := &channel{m: m, ws: &fakeWS{}, closed: make(chan struct{}), nodeID: "n_rep", connID: "conn-new", instance: "inst-new"}
	if err := m.activation(second); err != nil {
		t.Fatalf("replacement activation: %v", err)
	}
	rows, err := q.ListAudit(context.Background(), 20)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	var found bool
	for _, r := range rows {
		if r.Action != "node.channel_replace" {
			continue
		}
		found = true
		if r.Actor != "node:n_rep" {
			t.Fatalf("actor = %q — explicit node principal required", r.Actor)
		}
		if r.Result != "ok" {
			t.Fatalf("result = %q, want ok", r.Result)
		}
		var argv []string
		if err := json.Unmarshal([]byte(r.Argv), &argv); err != nil {
			t.Fatalf("argv not JSON: %v", err)
		}
		if len(argv) != 4 || argv[0] != "conn-old" || argv[1] != "conn-new" || argv[2] != "inst-old" || argv[3] != "inst-new" {
			t.Fatalf("argv = %v — want old/new conn+instance correlation", argv)
		}
	}
	if !found {
		t.Fatal("no node.channel_replace row — replacement unaudited")
	}
}

func TestChannelReplaceRejectionBounded(t *testing.T) {
	m, q := testManager(t)
	m.cfg.NodeChannelReplacePerMin = 1
	m.channels["n_flap"] = &channel{m: m, ws: &fakeWS{}, closed: make(chan struct{}), nodeID: "n_flap", connID: "live"}
	// first replacement consumes the within-rate slot
	if err := m.activation(&channel{m: m, ws: &fakeWS{}, closed: make(chan struct{}), nodeID: "n_flap", connID: "c1"}); err != nil {
		t.Fatalf("within-rate replacement: %v", err)
	}
	// subsequent attempts reject; only the first rejection audits per minute
	for i := 0; i < 5; i++ {
		if err := m.activation(&channel{m: m, ws: &fakeWS{}, closed: make(chan struct{}), nodeID: "n_flap", connID: "cx"}); err == nil {
			t.Fatal("beyond-rate replacement must reject")
		}
	}
	rows, _ := q.ListAudit(context.Background(), 50)
	denials := 0
	for _, r := range rows {
		if r.Action == "node.channel_replace" && r.Result == "deny:rate_limited" {
			denials++
		}
	}
	if denials != 1 {
		t.Fatalf("denial rows = %d, want exactly 1 — bounded cardinality against row-volume attack", denials)
	}
}
