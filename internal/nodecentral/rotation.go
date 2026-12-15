package nodecentral

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jedafe/terminu/internal/auth"
	"github.com/jedafe/terminu/internal/broker"
	"github.com/jedafe/terminu/internal/db/gen"
	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// ErrRotationPending is the catalogued rotation-unavailable conflict — at
// most one rotation per node may be pending, and a second attempt never
// overwrites recovery state.
var ErrRotationPending = errors.New("a key rotation is already pending for this node")

// ErrRotationOffline means initiation requires the online authenticated
// channel — queueing rotation for an offline node would strand durable
// pending state with no liveness.
var ErrRotationOffline = errors.New("node channel offline — rotation requires the authenticated channel")

// InitiateRotation durably allocates the next monotonic version plus the
// rotation nonce BEFORE rotate_key transmits — allocation-first is what
// makes versions unreusable even when central crashes mid-attempt.
func (m *Manager) InitiateRotation(ctx context.Context, nodeID string) error {
	node, err := m.q.GetNode(ctx, nodeID)
	if err != nil {
		return err
	}
	if node.RevokedAt.Valid {
		return fmt.Errorf("node revoked")
	}
	if node.PendingKeyState != "" {
		return ErrRotationPending
	}
	m.mu.Lock()
	ch := m.channels[nodeID]
	m.mu.Unlock()
	if ch == nil {
		return ErrRotationOffline
	}
	nonceBytes := make([]byte, 16)
	if _, err := rand.Read(nonceBytes); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceBytes)
	newVersion := int(node.HighestKeyVersion) + 1
	allocated, err := m.q.AllocateNodeRotation(ctx, gen.AllocateNodeRotationParams{
		PendingKeyVersion: sql.NullInt64{Int64: int64(newVersion), Valid: true},
		PendingKeyNonce:   sql.NullString{String: nonce, Valid: true},
		HighestKeyVersion: int64(newVersion),
		ID:                nodeID,
	})
	if err != nil {
		return err
	}
	if allocated == 0 {
		return ErrRotationPending // raced with another attempt — honest conflict
	}
	// durable allocation committed — only now may the frame transmit
	return ch.writeControl(ctx, &ncontrol.RotateKey{
		Envelope:      ncontrol.Envelope{V: 1, Type: ncontrol.TRotateKey},
		RotationNonce: nonce,
		NewKeyVersion: newVersion,
	})
}

// handleRotateKeyResponse verifies the dual-signed transcript, records the
// pending key atomically with verification, audits, marks the commit
// point-of-no-return durably, and only then transmits commit. Central
// closes the channel after commit so the next authentication proves which
// key the node actually activated.
func (m *Manager) handleRotateKeyResponse(ctx context.Context, ch *channel, f *ncontrol.RotateKeyResponse) error {
	node, err := m.q.GetNode(ctx, ch.nodeID)
	if err != nil {
		return err
	}
	if node.PendingKeyState != "requested" && node.PendingKeyState != "verified" {
		return fmt.Errorf("rotation response without a pending requested/verified rotation — protocol error")
	}
	if !node.PendingKeyNonce.Valid || f.RotationNonce != node.PendingKeyNonce.String {
		return fmt.Errorf("rotation response nonce mismatch — protocol error")
	}
	if !node.PendingKeyVersion.Valid || f.NewKeyVersion != int(node.PendingKeyVersion.Int64) {
		return fmt.Errorf("rotation response version mismatch — protocol error")
	}
	// verify the new key is well-formed and the transcript signatures are
	// exactly the canonical shape, each against its own key
	newPub, err := base64.RawURLEncoding.DecodeString(f.NewPublicKey)
	if err != nil || len(newPub) != 32 {
		return fmt.Errorf("new public key malformed — protocol error")
	}
	oldPub, err := base64.RawURLEncoding.DecodeString(node.PublicKey)
	if err != nil {
		return fmt.Errorf("stored current key undecodable")
	}
	transcript := ncontrol.RotateTranscript(node.ID, ch.connID,
		f.RotationNonce, f.OldKeyVersion, f.NewKeyVersion, f.NewPublicKey)
	oldSig, err := base64.RawURLEncoding.DecodeString(f.OldSignature)
	if err != nil || !ncontrol.VerifySignature(oldPub, transcript, oldSig) {
		return fmt.Errorf("old-key rotation signature invalid — possession unproven")
	}
	newSig, err := base64.RawURLEncoding.DecodeString(f.NewSignature)
	if err != nil || !ncontrol.VerifySignature(newPub, transcript, newSig) {
		return fmt.Errorf("new-key rotation signature invalid — possession unproven")
	}
	// both possession proofs verified — the verification transition and
	// its audit row commit in ONE transaction, exactly the enrollment
	// discipline: a privileged security transition must never exist
	// without its evidence nor the reverse. Best-effort audit after the
	// fact would let unaudited rotations through on write failure.
	fp := fingerprint(newPub)
	if node.PendingKeyState == "requested" {
		if m.db == nil {
			return fmt.Errorf("nodecentral: raw db handle not wired")
		}
		tx, err := m.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		tq := gen.New(m.db).WithTx(tx)
		verified, err := tq.VerifyNodeRotation(ctx, gen.VerifyNodeRotationParams{
			PendingPublicKey:      sql.NullString{String: f.NewPublicKey, Valid: true},
			PendingKeyFingerprint: sql.NullString{String: fp, Valid: true},
			ID:                    node.ID,
			PendingKeyNonce:       sql.NullString{String: f.RotationNonce, Valid: true},
		})
		if err != nil || verified == 0 {
			return fmt.Errorf("rotation verification commit failed")
		}
		if m.br != nil {
			if err := m.br.AuditTx(ctx, tx, broker.Op{
				Actor:  auth.NodePrincipal(node.ID),
				Action: "node.key_rotate",
				Target: node.ID,
				Risk:   broker.RiskControlled,
				Argv:   []string{"verify", fmt.Sprintf("version=%d", f.NewKeyVersion), "fingerprint=" + fp},
			}, "ok"); err != nil {
				return fmt.Errorf("rotation verification audit: %w — the transition rolls back rather than exist unaudited", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("rotation verification commit: %w", err)
		}
	}
	// the durable point of no return — commit marks BEFORE transmitting,
	// because the node may activate on receipt and central must never
	// abort afterward
	marked, err := m.q.MarkRotationCommitInProgress(ctx, gen.MarkRotationCommitInProgressParams{
		ID:              node.ID,
		PendingKeyNonce: sql.NullString{String: f.RotationNonce, Valid: true},
	})
	if err != nil || marked == 0 {
		return fmt.Errorf("rotation commit-mark failed — commit never transmits without the durable point of no return")
	}
	if err := ch.writeControl(ctx, &ncontrol.RotateKeyCommit{
		Envelope:      ncontrol.Envelope{V: 1, Type: ncontrol.TRotateKeyCommit},
		RotationNonce: f.RotationNonce,
		NewKeyVersion: f.NewKeyVersion,
	}); err != nil {
		return err
	}
	// central closes the channel after commit — the next authentication
	// proves which key the node actually activated
	ch.closeWithReason(reasonRotation, "rotation commit — reauthentication required")
	return nil
}

// resumeRotation applies the restart/reconnect recovery boundaries: the
// durable pending state is the only truth about where the rotation
// resumes, and each boundary's resumption is exactly what the spec proves
// safe. Returns without error when no rotation is pending.
func (m *Manager) resumeRotation(ctx context.Context, ch *channel) {
	node, err := m.q.GetNode(ctx, ch.nodeID)
	if err != nil || node.PendingKeyState == "" || !node.PendingKeyNonce.Valid {
		return
	}
	nonce := node.PendingKeyNonce.String
	version := int(node.PendingKeyVersion.Int64)
	switch node.PendingKeyState {
	case "requested":
		// retransmit is safe because node-side staging is idempotent for
		// exactly this nonce/version
		_ = ch.writeControl(ctx, &ncontrol.RotateKey{
			Envelope:      ncontrol.Envelope{V: 1, Type: ncontrol.TRotateKey},
			RotationNonce: nonce, NewKeyVersion: version,
		})
	case "verified":
		// the node cannot lawfully have activated — proceed to the
		// commit-mark step as if the response just arrived
		marked, err := m.q.MarkRotationCommitInProgress(ctx, gen.MarkRotationCommitInProgressParams{
			ID:              node.ID,
			PendingKeyNonce: sql.NullString{String: nonce, Valid: true},
		})
		if err != nil || marked == 0 {
			return
		}
		if err := ch.writeControl(ctx, &ncontrol.RotateKeyCommit{
			Envelope:      ncontrol.Envelope{V: 1, Type: ncontrol.TRotateKeyCommit},
			RotationNonce: nonce, NewKeyVersion: version,
		}); err == nil {
			ch.closeWithReason(reasonRotation, "rotation commit — reauthentication required")
		}
	case "commit_in_progress":
		// activation may or may not have happened — the authentication
		// itself answers. Old-key auth: retransmit the same commit;
		// new-key auth already promoted in the handshake.
		if !ch.rotationPromoted {
			if err := ch.writeControl(ctx, &ncontrol.RotateKeyCommit{
				Envelope:      ncontrol.Envelope{V: 1, Type: ncontrol.TRotateKeyCommit},
				RotationNonce: nonce, NewKeyVersion: version,
			}); err == nil {
				ch.closeWithReason(reasonRotation, "rotation commit retransmit — reauthentication required")
			}
		}
	}
}
