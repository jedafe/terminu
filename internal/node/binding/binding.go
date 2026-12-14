// Ref: .teos/sections/15-remote-node-daemon.md — node-local binding.
// keys.json is the authoritative private-key state; central.json the
// enrollment/binding metadata; control.lock the exclusive lifetime lock.
// All mutations are whole-file atomic replacements with strict modes —
// a crash mid-write never leaves a half-parsed key state.
package binding

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Layout inside the state directory (mode discipline from §15).
const (
	LockFile    = "control.lock"
	KeysFile    = "keys.json"
	NodePubFile = "node.pub" // convenience only — keys.json is authoritative
	CentralFile = "central.json"
)

// Keys is the authoritative key state — active key plus staged enrollment
// or rotation candidates. Private keys never leave this file.
type Keys struct {
	V             int    `json:"v"`
	ActiveKey     string `json:"active_key"`     // base64url raw private key (seed)
	ActiveVersion int    `json:"active_version"` // central-visible key version
	StagedKey     string `json:"staged_key"`     // enrollment/rotation candidate seed, empty when none
	StagedVersion int    `json:"staged_version"` // version the staged key enrolls/rotates as
}

// Central is the enrolled binding metadata — where this node belongs.
type Central struct {
	V            int    `json:"v"`
	NodeID       string `json:"node_id"`
	CentralURL   string `json:"central_url"`
	ControlPath  string `json:"control_path"`
	RegisteredAt string `json:"registered_at"`
	TLSMode      string `json:"tls_mode"`
	TLSCAPEM     string `json:"tls_ca_pem,omitempty"`
	TLSSPKI      string `json:"tls_spki_sha256,omitempty"`
	KeyVersion   int    `json:"key_version"`
}

// Store is the node-local binding root.
type Store struct {
	Dir string
}

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// the state root is never world-accessible — tighten rather than
	// silently trusting umask history
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	return &Store{Dir: dir}, nil
}

// Lock holds the exclusive nonblocking advisory lock for process
// lifetime — two control processes must never tear keys.json. Returns
// ErrLocked when another live control holds it.
func (s *Store) Lock() (*os.File, error) {
	path := filepath.Join(s.Dir, LockFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, ErrLocked
	}
	return f, nil
}

// ErrLocked means another control process owns this state directory.
var ErrLocked = errors.New("another terminu-node control process holds this state directory")

// atomicWrite is whole-file replacement discipline: write temp in the
// same directory, fsync, rename — readers never see partial content.
func atomicWrite(dir, name string, mode os.FileMode, data []byte) error {
	tmp, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, mode); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, name))
}

// LoadKeys reads the authoritative key state — absent means never enrolled.
func (s *Store) LoadKeys() (*Keys, error) {
	buf, err := os.ReadFile(filepath.Join(s.Dir, KeysFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var k Keys
	if err := json.Unmarshal(buf, &k); err != nil {
		return nil, fmt.Errorf("keys.json corrupt: %w", err)
	}
	return &k, nil
}

// SaveKeys persists key state atomically — mode 0600, never world-readable.
func (s *Store) SaveKeys(k *Keys) error {
	buf, err := json.Marshal(k)
	if err != nil {
		return err
	}
	if err := atomicWrite(s.Dir, KeysFile, 0600, buf); err != nil {
		return err
	}
	// node.pub is convenience-only derived material — rewrite it in step
	if k.ActiveKey != "" {
		seed, err := base64.RawURLEncoding.DecodeString(k.ActiveKey)
		if err == nil && len(seed) == ed25519.SeedSize {
			priv := ed25519.NewKeyFromSeed(seed)
			pub := priv.Public().(ed25519.PublicKey)
			_ = atomicWrite(s.Dir, NodePubFile, 0644,
				[]byte(base64.RawURLEncoding.EncodeToString(pub)+"\n"))
		}
	}
	return nil
}

// LoadCentral reads the enrollment binding — absent means unenrolled.
func (s *Store) LoadCentral() (*Central, error) {
	buf, err := os.ReadFile(filepath.Join(s.Dir, CentralFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c Central
	if err := json.Unmarshal(buf, &c); err != nil {
		return nil, fmt.Errorf("central.json corrupt: %w", err)
	}
	return &c, nil
}

// SaveCentral persists binding metadata atomically.
func (s *Store) SaveCentral(c *Central) error {
	buf, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return atomicWrite(s.Dir, CentralFile, 0600, buf)
}

// StageEnrollmentKey implements the crash-recovery ordering: the
// enrollment-candidate key is durably staged BEFORE the network exchange,
// and the same staged key is reused across transport/process retries so
// the idempotent same-key retry cannot fail because the key changed.
func (s *Store) StageEnrollmentKey() (*Keys, ed25519.PrivateKey, error) {
	k, err := s.LoadKeys()
	if err != nil {
		return nil, nil, err
	}
	if k == nil {
		k = &Keys{V: 1}
	}
	if k.StagedKey != "" {
		seed, err := base64.RawURLEncoding.DecodeString(k.StagedKey)
		if err == nil && len(seed) == ed25519.SeedSize {
			return k, ed25519.NewKeyFromSeed(seed), nil
		}
		// corrupt staged material is overwritten — it never enrolled
		// anything because staging precedes the exchange
	}
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, nil, err
	}
	k.StagedKey = base64.RawURLEncoding.EncodeToString(priv.Seed())
	k.StagedVersion = 1
	if err := s.SaveKeys(k); err != nil {
		return nil, nil, err
	}
	return k, priv, nil
}

// PromoteStagedKey completes enrollment or rotation: the staged key
// becomes active at its staged version.
func (s *Store) PromoteStagedKey() error {
	k, err := s.LoadKeys()
	if err != nil {
		return err
	}
	if k == nil || k.StagedKey == "" {
		return errors.New("no staged key to promote")
	}
	k.ActiveKey = k.StagedKey
	k.ActiveVersion = k.StagedVersion
	k.StagedKey = ""
	k.StagedVersion = 0
	return s.SaveKeys(k)
}

// Purge removes the binding — the uninstall purge path's local half.
// Key material destruction is whole-file removal after the lock proves
// no live control process depends on it.
func (s *Store) Purge() error {
	for _, name := range []string{KeysFile, NodePubFile, CentralFile} {
		if err := os.Remove(filepath.Join(s.Dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
