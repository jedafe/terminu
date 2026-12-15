package binding

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
)

// StageRotationKey implements the idempotent staging contract: a repeated
// rotate_key for the same nonce/version returns the already-staged key
// rather than generating a second candidate; a newer rotation discards
// stale staged material because central never reuses versions, so an
// older staged attempt is provably abandoned. Staging never activates —
// activation is commit's alone.
func (s *Store) StageRotationKey(nonce string, version int) (ed25519.PublicKey, error) {
	k, err := s.LoadKeys()
	if err != nil {
		return nil, err
	}
	if k == nil || k.ActiveKey == "" {
		return nil, errors.New("not enrolled — rotation requires an active binding")
	}
	if k.RotationKey != "" && k.RotationNonce == nonce && k.RotationVersion == version {
		seed, err := base64.RawURLEncoding.DecodeString(k.RotationKey)
		if err == nil && len(seed) == ed25519.SeedSize {
			priv := ed25519.NewKeyFromSeed(seed)
			return priv.Public().(ed25519.PublicKey), nil
		}
	}
	// a different staged rotation is stale — central allocates versions
	// monotonically, so the older attempt can never lawfully complete
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	k.RotationKey = base64.RawURLEncoding.EncodeToString(priv.Seed())
	k.RotationVersion = version
	k.RotationNonce = nonce
	if err := s.SaveKeys(k); err != nil {
		return nil, err
	}
	return priv.Public().(ed25519.PublicKey), nil
}

// ActivateRotationKey is commit: the staged candidate for exactly this
// nonce/version becomes active in one atomic replacement, and the prior
// key is retained as retired inside the same write — retention until
// central confirms promotion is what makes a lost commit recoverable
// rather than a lockout.
func (s *Store) ActivateRotationKey(nonce string, version int) error {
	k, err := s.LoadKeys()
	if err != nil {
		return err
	}
	if k == nil || k.RotationKey == "" {
		return errors.New("no staged rotation — commit without staging is a protocol error")
	}
	if k.RotationNonce != nonce || k.RotationVersion != version {
		return fmt.Errorf("commit for a different rotation — protocol error")
	}
	k.RetiredKey = k.ActiveKey
	k.RetiredVersion = k.ActiveVersion
	k.ActiveKey = k.RotationKey
	k.ActiveVersion = k.RotationVersion
	k.RotationKey = ""
	k.RotationVersion = 0
	k.RotationNonce = ""
	return s.SaveKeys(k)
}

// AbortRotation discards staged material for the exact nonce/version;
// abort before commit leaves the old key active, which is exactly why
// abort exists at all.
func (s *Store) AbortRotation(nonce string, version int) error {
	k, err := s.LoadKeys()
	if err != nil {
		return err
	}
	if k == nil || k.RotationKey == "" {
		return nil // nothing staged — abort is idempotent cleanup
	}
	if k.RotationNonce != nonce || k.RotationVersion != version {
		return fmt.Errorf("abort for a different rotation — protocol error")
	}
	k.RotationKey = ""
	k.RotationVersion = 0
	k.RotationNonce = ""
	return s.SaveKeys(k)
}

// ConfirmPromotion deletes the retired key — central's ready frame
// carrying the new current version is the only confirmation that lets
// the node forget the old private key.
func (s *Store) ConfirmPromotion(version int) error {
	k, err := s.LoadKeys()
	if err != nil {
		return err
	}
	if k == nil || k.RetiredKey == "" {
		return nil
	}
	if k.ActiveVersion != version {
		return nil // not yet promoted centrally — retention continues
	}
	k.RetiredKey = ""
	k.RetiredVersion = 0
	return s.SaveKeys(k)
}

// RotationKeys exposes the active and staged keypairs for transcript
// signing — the rotation proof requires possession of both.
func (s *Store) RotationKeys() (active ed25519.PrivateKey, staged ed25519.PrivateKey, err error) {
	k, err := s.LoadKeys()
	if err != nil {
		return nil, nil, err
	}
	if k == nil || k.ActiveKey == "" {
		return nil, nil, errors.New("no active key")
	}
	seed, err := base64.RawURLEncoding.DecodeString(k.ActiveKey)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, nil, errors.New("active key malformed")
	}
	active = ed25519.NewKeyFromSeed(seed)
	if k.RotationKey != "" {
		rseed, err := base64.RawURLEncoding.DecodeString(k.RotationKey)
		if err == nil && len(rseed) == ed25519.SeedSize {
			staged = ed25519.NewKeyFromSeed(rseed)
		}
	}
	return active, staged, nil
}
