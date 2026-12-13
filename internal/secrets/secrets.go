// Ref: .teos/sections/09-security-execution-broker.md (secret store),
// .teos/sections/08-infrastructure-view.md (secret references).
// The encrypted secret store: nacl secretbox entries keyed by
// TU_SECRETS_KEY, addressed by opaque secret_ref ids. First consumer is
// SSH profile key/password material (Phase 06). The store never logs,
// exports, or returns values through any API projection — resolution
// happens inside the connection-establishment path only.
package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"golang.org/x/crypto/nacl/secretbox"
)

// ErrNoKey marks store operations that need TU_SECRETS_KEY when it is
// unset — boot wires this honestly rather than silently dropping secrets.
var ErrNoKey = errors.New("secrets key not configured")

// ErrUnknownRef marks a Get/Delete for a ref that does not exist.
var ErrUnknownRef = errors.New("unknown secret_ref")

// ErrBadKey marks a TU_SECRETS_KEY that is not base64-encoded 32 bytes,
// or that fails the file's key-check sentinel — the honest difference
// between "misconfigured" and "wrong key for existing secrets".
var ErrBadKey = errors.New("invalid secrets key")

// sealed is one encrypted entry: the random nonce and the secretbox
// output, both base64. CreatedAt is operator-debugging metadata only.
type sealed struct {
	Nonce     string `json:"nonce"`
	Box       string `json:"box"`
	CreatedAt string `json:"created_at"`
}

// fileFormat is the on-disk shape: versioned, a key-check sentinel so a
// wrong key fails at open rather than at first use, and per-entry sealed
// boxes. The file itself is mode 0600 throughout.
type fileFormat struct {
	Version int               `json:"version"`
	Check   *sealed           `json:"check,omitempty"`
	Entries map[string]sealed `json:"entries"`
}

// sentinelPlain is the known plaintext of the key-check entry. Its
// secrecy is irrelevant — it authenticates the key, nothing more.
const sentinelPlain = "terminu-secrets-key-check-v1"

// Store is a single-file encrypted secret store. Concurrent access is
// serialized; writes are atomic (tmp + rename) so a crash mid-write
// never corrupts existing entries.
type Store struct {
	mu     sync.Mutex
	path   string
	key    [32]byte
	hasKey bool
	file   fileFormat
}

// Open loads or initializes the store at path. keyB64 is the
// TU_SECRETS_KEY value — base64-encoded 32 bytes. When the file already
// carries entries (or the sentinel), a missing key is ErrNoKey and a
// wrong or malformed key is ErrBadKey — boot fails honestly instead of
// silently dropping or misreading secrets. A missing file with no key is
// a valid disabled store: Put will refuse until the key exists.
func Open(path, keyB64 string) (*Store, error) {
	s := &Store{path: path, file: fileFormat{Version: 1, Entries: map[string]sealed{}}}
	if keyB64 != "" {
		raw, err := base64.StdEncoding.DecodeString(keyB64)
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("%w: TU_SECRETS_KEY must be base64-encoded 32 bytes (openssl rand -base64 32)", ErrBadKey)
		}
		copy(s.key[:], raw)
		s.hasKey = true
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.file); err != nil {
		return nil, fmt.Errorf("secrets store at %s is unreadable: %w", path, err)
	}
	if s.file.Version != 1 {
		return nil, fmt.Errorf("secrets store version %d unsupported", s.file.Version)
	}
	if s.file.Entries == nil {
		s.file.Entries = map[string]sealed{}
	}
	if s.file.Check == nil && len(s.file.Entries) == 0 {
		return s, nil // an empty pre-key file carries no obligations
	}
	if !s.hasKey {
		return nil, fmt.Errorf("%w: secrets exist at %s — set TU_SECRETS_KEY rather than dropping them", ErrNoKey, path)
	}
	if s.file.Check == nil {
		return nil, fmt.Errorf("%w: store at %s carries entries but no key-check sentinel — corrupted or hand-edited", ErrBadKey, path)
	}
	plain, ok := s.unsealEntry(*s.file.Check)
	if !ok || string(plain) != sentinelPlain {
		return nil, fmt.Errorf("%w: key does not match the secrets store at %s", ErrBadKey, path)
	}
	return s, nil
}

// Enabled reports whether Put/Get can run — the key is configured.
func (s *Store) Enabled() bool { return s.hasKey }

// Has reports whether ref exists. It answers metadata, not content.
func (s *Store) Has(ref string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.file.Entries[ref]
	return ok
}

// Put seals value under a freshly minted opaque ref and persists
// atomically. The store copies defensively and never retains the input
// slice; zeroing the caller's copy is the caller's business.
func (s *Store) Put(value []byte) (string, error) {
	if !s.hasKey {
		return "", ErrNoKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file.Check == nil {
		check := s.seal([]byte(sentinelPlain))
		s.file.Check = &check
	}
	ref := mintRef()
	s.file.Entries[ref] = s.seal(append([]byte(nil), value...))
	if err := s.persist(); err != nil {
		delete(s.file.Entries, ref)
		return "", err
	}
	return ref, nil
}

// Get unseals ref. Errors are ErrUnknownRef for absence and a bare
// authentication failure for corruption or key rotation — both honest,
// neither retryable by the caller.
func (s *Store) Get(ref string) ([]byte, error) {
	if !s.hasKey {
		return nil, ErrNoKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.file.Entries[ref]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownRef, ref)
	}
	plain, dok := s.unsealEntry(entry)
	if !dok {
		return nil, fmt.Errorf("secret %s failed authentication — store corrupted or key rotated", ref)
	}
	return plain, nil
}

// Delete removes ref and persists. Deleting an absent ref is a no-op —
// garbage-collection callers should not have to race-check first.
func (s *Store) Delete(ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.file.Entries[ref]; !ok {
		return nil
	}
	delete(s.file.Entries, ref)
	return s.persist()
}

// Refs lists current refs — metadata for garbage collection, never
// content. Sorted: map iteration order would randomize every listing,
// which is jitter the operator can see and flakiness tests inherit.
func (s *Store) Refs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.file.Entries))
	for ref := range s.file.Entries {
		out = append(out, ref)
	}
	sort.Strings(out)
	return out
}

func mintRef() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		panic(err) // crypto/rand failure is unrecoverable-by-design territory
	}
	return "sec_" + hex.EncodeToString(buf)
}

func (s *Store) seal(plain []byte) sealed {
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		panic(err)
	}
	box := secretbox.Seal(nil, plain, &nonce, &s.key)
	return sealed{
		Nonce:     base64.StdEncoding.EncodeToString(nonce[:]),
		Box:       base64.StdEncoding.EncodeToString(box),
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
}

func (s *Store) unsealEntry(entry sealed) ([]byte, bool) {
	nonceRaw, err := base64.StdEncoding.DecodeString(entry.Nonce)
	if err != nil || len(nonceRaw) != 24 {
		return nil, false
	}
	boxRaw, err := base64.StdEncoding.DecodeString(entry.Box)
	if err != nil {
		return nil, false
	}
	var nonce [24]byte
	copy(nonce[:], nonceRaw)
	return secretbox.Open(nil, boxRaw, &nonce, &s.key)
}

// persist writes the file atomically: same-dir tmp + fsync + rename,
// mode 0600 throughout. A crash lands on either side of the rename,
// never inside the file.
func (s *Store) persist() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return err
	}
	data, err := json.Marshal(s.file)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path)
}
