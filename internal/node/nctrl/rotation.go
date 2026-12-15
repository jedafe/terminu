package nctrl

import (
	"context"
	"encoding/base64"

	"github.com/jedafe/terminu/internal/node/ncontrol"
)

// handleRotateKey stages the candidate idempotently and answers with the
// dual-signed possession proof — the transcript is signed by both the
// active key and the staged candidate, exactly the registered canonical
// shape. Staging is durable BEFORE the response transmits, so a crash
// after staging replays the same candidate rather than generating anew.
func (c *Control) handleRotateKey(ctx context.Context, mconn *mc, f *ncontrol.RotateKey) {
	pub, err := c.store.StageRotationKey(f.RotationNonce, f.NewKeyVersion)
	if err != nil {
		c.log.Warn("rotation staging failed", "err", err)
		return
	}
	active, staged, err := c.store.RotationKeys()
	if err != nil || staged == nil {
		c.log.Warn("rotation keys unreadable", "err", err)
		return
	}
	pubB64 := base64.RawURLEncoding.EncodeToString(pub)
	keys := c.currentKeys()
	transcript := ncontrol.RotateTranscript(c.central.NodeID, mconn.ch.ConnID,
		f.RotationNonce, keys.ActiveVersion, f.NewKeyVersion, pubB64)
	resp := &ncontrol.RotateKeyResponse{
		Envelope:      ncontrol.Envelope{V: 1, Type: ncontrol.TRotateKeyResponse},
		RotationNonce: f.RotationNonce,
		OldKeyVersion: keys.ActiveVersion,
		NewKeyVersion: f.NewKeyVersion,
		NewPublicKey:  pubB64,
		OldSignature:  base64.RawURLEncoding.EncodeToString(ncontrol.Sign(active, transcript)),
		NewSignature:  base64.RawURLEncoding.EncodeToString(ncontrol.Sign(staged, transcript)),
	}
	if err := mconn.writeControl(ctx, resp); err != nil {
		c.log.Warn("rotation response write failed", "err", err)
	}
}

// handleRotateKeyCommit activates the staged candidate atomically — the
// point after which this node authenticates with the new key. Activation
// retains the old key in the same durable write; deletion waits for
// central's ready-frame promotion confirmation, never commit alone.
func (c *Control) handleRotateKeyCommit(ctx context.Context, mconn *mc, f *ncontrol.RotateKeyCommit) {
	if err := c.store.ActivateRotationKey(f.RotationNonce, f.NewKeyVersion); err != nil {
		c.log.Warn("rotation activation refused", "err", err)
		return
	}
	// reload the live snapshot so this incarnation's state is honest even
	// before the close/reconnect cycle re-reads it
	if keys, err := c.store.LoadKeys(); err == nil && keys != nil {
		c.keysMu.Lock()
		c.keys = keys
		c.keysMu.Unlock()
	}
	c.log.Info("rotation activated", "version", f.NewKeyVersion)
	// central closes the channel after commit — the next incarnation
	// authenticates with the new key and proves activation happened. The
	// close here is local honesty: this incarnation's key no longer
	// reflects the active truth, so it must not continue answering.
	mconn.ch.WS.Close(1000, "key rotation activated — reauthenticating")
}

// handleRotateKeyAbort discards staged material for the exact rotation —
// pre-commit abort leaves the active key untouched.
func (c *Control) handleRotateKeyAbort(f *ncontrol.RotateKeyAbort) {
	if err := c.store.AbortRotation(f.RotationNonce, f.NewKeyVersion); err != nil {
		c.log.Warn("rotation abort mismatch", "err", err)
	}
}

// confirmPromotionIfReady applies the ready-frame promotion confirmation:
// central reporting our active version as current proves promotion, and
// only that proof lets the retired key leave the durable file.
func (c *Control) confirmPromotionIfReady(readyVersion int) {
	keys := c.currentKeys()
	if keys == nil || keys.RetiredKey == "" {
		return
	}
	if readyVersion != keys.ActiveVersion {
		return
	}
	if err := c.store.ConfirmPromotion(readyVersion); err != nil {
		c.log.Warn("promotion confirmation write failed", "err", err)
		return
	}
	if keys2, err := c.store.LoadKeys(); err == nil && keys2 != nil {
		c.keysMu.Lock()
		c.keys = keys2
		c.keysMu.Unlock()
	}
	c.log.Info("rotation promotion confirmed — retired key discarded", "version", readyVersion)
}
