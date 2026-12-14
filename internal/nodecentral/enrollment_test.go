package nodecentral

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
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
	return New(cfg, q, d), q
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
