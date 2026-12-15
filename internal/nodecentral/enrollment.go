// Enrollment central truth: operator mint of manual-delivery bundles and
// the public machine consume endpoint logic. The consume+create mutation
// is one transaction; an otherwise identical same-public-key retry is
// idempotently answered because a response may have been lost after commit.
package nodecentral

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"strings"
	"time"

	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/enroll"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// enrollment validation failure classes — mapped to registered API error
// codes by the HTTP layer.
var (
	ErrEnrollmentUnknown = errors.New("enrollment unknown")
	ErrEnrollmentExpired = errors.New("enrollment expired")
	ErrEnrollmentRevoked = errors.New("enrollment revoked")
	ErrBadSecret         = errors.New("enrollment secret mismatch")
	ErrBadSignature      = errors.New("proof-of-possession signature invalid")
	ErrNodeIDConflict    = errors.New("candidate node id conflict")
	ErrProtocolIncompat  = errors.New("no control/host protocol overlap")
	ErrBadRequest        = errors.New("enrollment request malformed")
)

// MintEnrollment implements the operator manual-delivery creation path —
// the plaintext secret/bundle are returned once and never persisted;
// central stores the SHA256 digest only.
func (m *Manager) MintEnrollment(ctx context.Context, ttlSec int, tls enroll.TLSTrust, createdBy string) (string, *enroll.Bundle, error) {
	if ttlSec <= 0 {
		ttlSec = m.cfg.NodeEnrollTTLSec
	}
	if ttlSec > m.cfg.NodeEnrollMaxTTLSec {
		return "", nil, fmt.Errorf("ttl %d exceeds maximum %d", ttlSec, m.cfg.NodeEnrollMaxTTLSec)
	}
	if err := enroll.ValidateTLS(&tls); err != nil {
		return "", nil, err
	}
	publicURL := strings.TrimSuffix(m.cfg.PublicURL, "/")
	if err := enroll.ValidateCentralURL(publicURL); err != nil {
		return "", nil, fmt.Errorf("TU_PUBLIC_URL unusable for enrollment: %w", err)
	}
	secret, err := enroll.NewSecret()
	if err != nil {
		return "", nil, err
	}
	enrollmentID := newID("e_")
	nodeID := newID("n_")
	expires := m.now().Add(time.Duration(ttlSec) * time.Second).UTC()

	digest := sha256.Sum256(secret)
	row := gen.CreateNodeEnrollmentParams{
		ID:              enrollmentID,
		CandidateNodeID: nodeID,
		CentralUrl:      publicURL,
		SecretDigest:    hex.EncodeToString(digest[:]),
		TlsMode:         tls.Mode,
		Delivery:        "manual",
		CreatedBy:       createdBy,
		ExpiresAt:       expires.Format(time.RFC3339),
	}
	if tls.Mode == "ca" {
		row.TlsCaPem = sql.NullString{String: tls.CAPEM, Valid: true}
	}
	if tls.Mode == "pin" {
		row.TlsSpkiSha256 = sql.NullString{String: tls.SPKISHA256, Valid: true}
	}
	if _, err := m.q.CreateNodeEnrollment(ctx, row); err != nil {
		return "", nil, fmt.Errorf("enrollment row: %w", err)
	}

	bundle := &enroll.Bundle{
		V:            1,
		CentralURL:   publicURL,
		EnrollmentID: enrollmentID,
		NodeID:       nodeID,
		Secret:       base64.RawURLEncoding.EncodeToString(secret),
		ExpiresAt:    expires.Format(time.RFC3339),
		TLS:          tls,
	}
	text, err := enroll.Encode(bundle, m.cfg.NodeEnrollBundleMaxKB*1024)
	if err != nil {
		return "", nil, err
	}
	return text, bundle, nil
}

// ConsumeEnrollment validates the machine request then atomically consumes
// the enrollment and creates the node row in one transaction. Every
// validation precedes mutation; the idempotent same-key retry is answered
// because the response may have been lost after commit.
func (m *Manager) ConsumeEnrollment(ctx context.Context, req *enroll.Request) (*enroll.Response, error) {
	if req.V != 1 || req.EnrollmentID == "" || req.NodeID == "" || req.Secret == "" ||
		req.PublicKey == "" || req.KeyVersion < 1 || req.KeySignature == "" {
		return nil, ErrBadRequest
	}
	row, err := m.q.GetNodeEnrollment(ctx, req.EnrollmentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrEnrollmentUnknown
	}
	if err != nil {
		return nil, err
	}
	if row.CandidateNodeID != req.NodeID {
		return nil, ErrEnrollmentUnknown // generic — no candidate enumeration
	}
	// secret verification precedes every state disclosure — expiry and
	// revocation answers must never reach a caller who has not proven
	// secret possession, or enrollment state scannable by id alone
	// becomes an oracle. Constant-time comparison class of check.
	secretRaw, err := base64.RawURLEncoding.DecodeString(req.Secret)
	if err != nil || len(secretRaw) != 32 {
		return nil, ErrBadSecret
	}
	digest := sha256.Sum256(secretRaw)
	if !constantTimeEq(hex.EncodeToString(digest[:]), row.SecretDigest) {
		return nil, ErrBadSecret
	}

	now := m.now()
	if exp, err := time.Parse(time.RFC3339, row.ExpiresAt); err == nil && now.After(exp) {
		return nil, ErrEnrollmentExpired
	}
	if row.RevokedAt.Valid {
		return nil, ErrEnrollmentRevoked
	}

	// proof of possession over the exact transcript
	pubRaw, err := base64.RawURLEncoding.DecodeString(req.PublicKey)
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		return nil, ErrBadRequest
	}
	sig, err := base64.RawURLEncoding.DecodeString(req.KeySignature)
	if err != nil {
		return nil, ErrBadSignature
	}
	transcript := ncontrol.EnrollTranscript(req.EnrollmentID, req.NodeID, req.PublicKey, req.KeyVersion)
	if !ncontrol.VerifySignature(pubRaw, transcript, sig) {
		return nil, ErrBadSignature
	}

	// protocol overlap — never register a node that can never connect
	if req.ControlProtocol.Max < ncontrol.ProtoMin || req.ControlProtocol.Min > ncontrol.ProtoMax {
		return nil, ErrProtocolIncompat
	}
	selected := min(req.ControlProtocol.Max, ncontrol.ProtoMax)

	// already consumed: idempotent same-key retry only
	fp := fingerprint(pubRaw)
	if row.ConsumedAt.Valid {
		if row.ConsumedPublicKey.Valid && row.ConsumedPublicKey.String == req.PublicKey &&
			row.ConsumedKeyVersion.Valid && int(row.ConsumedKeyVersion.Int64) == req.KeyVersion {
			node, err := m.q.GetNode(ctx, req.NodeID)
			if err != nil {
				return nil, fmt.Errorf("consumed enrollment without node row — transaction inconsistency")
			}
			return &enroll.Response{
				V:                1,
				NodeID:           node.ID,
				SelectedProtocol: int(node.ControlProtoMax),
				CentralVersion:   centralVersion(),
				RegisteredAt:     node.EnrolledAt,
				ControlPath:      enroll.ControlWSPath,
			}, nil
		}
		// Ref: §15 — "a different key is generic unauthorized": the
		// enrollment is bound to its originally consumed key, so a valid
		// signature from any other key is a possession-proof failure
		// indistinguishable from a bad signature — never a consumable
		// state oracle.
		return nil, ErrBadSignature
	}

	// atomic consume+create — one transaction, either both or neither
	if m.db == nil {
		return nil, fmt.Errorf("nodecentral: raw db handle not wired")
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	tq := gen.New(m.db).WithTx(tx)

	if _, err := tq.ConsumeNodeEnrollment(ctx, gen.ConsumeNodeEnrollmentParams{
		ConsumedPublicKey:      sql.NullString{String: req.PublicKey, Valid: true},
		ConsumedKeyVersion:     sql.NullInt64{Int64: int64(req.KeyVersion), Valid: true},
		ConsumedKeyFingerprint: sql.NullString{String: fp, Valid: true},
		ID:                     req.EnrollmentID,
	}); err != nil {
		return nil, fmt.Errorf("consume write: %w", err)
	}
	registeredAt := now.UTC().Format(time.RFC3339)
	if err := tq.CreateNode(ctx, gen.CreateNodeParams{
		ID:                req.NodeID,
		EnrollmentID:      sql.NullString{String: req.EnrollmentID, Valid: true},
		PublicKey:         req.PublicKey,
		KeyFingerprint:    fp,
		KeyVersion:        int64(req.KeyVersion),
		HighestKeyVersion: int64(req.KeyVersion),
		Hostname:          req.Host.Hostname,
		OsUser:            req.Host.OSUser,
		BootID:            req.Host.BootID,
		BuildVersion:      req.Build.Version,
		Goos:              req.Build.GOOS,
		Goarch:            req.Build.GOARCH,
		ControlProtoMin:   int64(req.ControlProtocol.Min),
		ControlProtoMax:   int64(req.ControlProtocol.Max),
		HostProtoMin:      int64(req.HostProtocol.Min),
		HostProtoMax:      int64(req.HostProtocol.Max),
		TlsMode:           row.TlsMode,
		CentralUrl:        row.CentralUrl,
		EnrolledAt:        registeredAt,
	}); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "unique") {
			return nil, ErrNodeIDConflict
		}
		return nil, fmt.Errorf("node row: %w", err)
	}
	// security evidence inside the same transaction: identity creation
	// and its audit row commit atomically — neither exists without the
	// other (ADR-004's no-silent-privileged-mutation applied to machine
	// evidence). The idempotent retry path above writes no second row —
	// the evidence exists from the original consumption. Argv carries the
	// registry-required correlation: enrollment ID, key fingerprint, TLS
	// mode, delivery — never secret material.
	if m.br != nil {
		if err := m.br.AuditTx(ctx, tx, broker.Op{
			Actor:  auth.NodePrincipal(req.NodeID),
			Action: "node.enroll",
			Target: req.NodeID,
			Risk:   broker.RiskControlled,
			Argv:   []string{req.EnrollmentID, fp, row.TlsMode, row.Delivery},
		}, "ok"); err != nil {
			return nil, fmt.Errorf("enrollment audit: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("consume+create commit: %w", err)
	}

	m.emitEvent("node.changed", map[string]any{"node_id": req.NodeID})
	return &enroll.Response{
		V:                1,
		NodeID:           req.NodeID,
		SelectedProtocol: selected,
		CentralVersion:   centralVersion(),
		RegisteredAt:     registeredAt,
		ControlPath:      enroll.ControlWSPath,
	}, nil
}

// constantTimeEq compares hex digests without early exit — the enrollment
// secret digest never leaks match position through timing.
func constantTimeEq(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var acc byte
	for i := range a {
		acc |= a[i] ^ b[i]
	}
	return acc == 0
}
