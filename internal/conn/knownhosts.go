// Ref: .teos/sections/08-infrastructure-view.md — host verification.
// Trust-on-first-use with an explicit operator decision, never implicit:
// unknown keys fail with the fingerprint the operator needs; changed keys
// hard-fail until re-trusted. The store file is standard OpenSSH
// known_hosts format — operators can inspect it with standard tools, and
// entries written here interoperate with anything else reading the file.
package conn

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// HostKeyUnknownError is the trust-on-first-use refusal: the host is not
// in the store. It carries everything the trust flow needs to present
// the decision — key type, SHA256 fingerprint, and the key itself in
// authorized-key wire encoding so the operator's acceptance can record
// exactly what was presented, never a re-fetched substitute.
type HostKeyUnknownError struct {
	HostPort    string // normalized known_hosts form ([host]:port or host)
	KeyType     string
	Fingerprint string // ssh.FingerprintSHA256
	Key         string // base64 wire encoding of the presented public key
}

func (e *HostKeyUnknownError) Error() string {
	return fmt.Sprintf("host key unknown for %s (%s %s)", e.HostPort, e.KeyType, e.Fingerprint)
}

// HostKeyChangedError is the hard failure: the presented key differs
// from the stored trust. It never auto-resolves — the operator must
// re-trust explicitly after verifying out-of-band.
type HostKeyChangedError struct {
	HostPort          string
	KeyType           string
	Fingerprint       string // presented
	StoredFingerprint string // first stored key of this type, for display
	Key               string // presented key, base64 wire encoding
}

func (e *HostKeyChangedError) Error() string {
	return fmt.Sprintf("host key CHANGED for %s (presented %s, stored %s)", e.HostPort, e.Fingerprint, e.StoredFingerprint)
}

// TrustStore owns verification and trust recording over the known_hosts
// file at path. A missing file is an empty store, not an error.
type TrustStore struct {
	mu   sync.Mutex
	path string
}

func NewTrustStore(path string) *TrustStore {
	return &TrustStore{path: path}
}

// NormalizeHostPort canonicalizes the dial address into the known_hosts
// lookup form exactly once — every verification and trust write keys off
// the same shape, so a fingerprint decision can never be keyed two ways.
func NormalizeHostPort(host string, port int) string {
	return knownhosts.Normalize(net.JoinHostPort(host, fmt.Sprintf("%d", port)))
}

// NormalizeHostPortString canonicalizes an already-joined hostport the
// same way — caller-supplied forms like "host:22" collapse to the
// standard bare-host shape the file actually stores, so a revocation
// can never miss the entry it means by shape alone.
func NormalizeHostPortString(hostPort string) string {
	return knownhosts.Normalize(hostPort)
}

// Callback builds the ssh.HostKeyCallback for dialing. Verification is
// the pinned library's; this layer's job is classification — unknown vs
// changed — with the presented key carried either way.
func (ts *TrustStore) Callback() ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := ts.verify(hostname, remote, key)
		if err == nil {
			return nil
		}
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) {
			return err // io/parse failures fail closed, unclassified
		}
		hostPort := knownhosts.Normalize(hostname)
		fp := ssh.FingerprintSHA256(key)
		enc := encodeKey(key)
		if len(keyErr.Want) == 0 {
			return &HostKeyUnknownError{
				HostPort: hostPort, KeyType: key.Type(),
				Fingerprint: fp, Key: enc,
			}
		}
		return &HostKeyChangedError{
			HostPort: hostPort, KeyType: key.Type(),
			Fingerprint: fp, StoredFingerprint: ssh.FingerprintSHA256(keyErr.Want[0].Key),
			Key: enc,
		}
	}
}

func (ts *TrustStore) verify(hostname string, remote net.Addr, key ssh.PublicKey) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	files := []string{}
	if _, err := os.Stat(ts.path); err == nil {
		files = append(files, ts.path)
	}
	// An empty file list still yields a working verifier — every host is
	// simply unknown, which is the correct empty-store truth.
	cb, err := knownhosts.New(files...)
	if err != nil {
		return err
	}
	return cb(hostname, remote, key)
}

// Trust records key for hostPort in standard known_hosts format.
// replace=false appends a new entry; replace=true first filters prior
// plain entries for the same host+keytype — re-trust after a change is
// exactly one entry, never an accumulating history of stale keys. The
// write rewrites the whole file atomically (tmp+rename) so a crash never
// leaves a half-written trust decision.
func (ts *TrustStore) Trust(hostPort string, key ssh.PublicKey, replace bool) error {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	line := knownhosts.Line([]string{hostPort}, key)
	var prior []string
	if data, err := os.ReadFile(ts.path); err == nil {
		for _, existing := range strings.Split(string(data), "\n") {
			if existing == "" {
				continue
			}
			if replace && entryMatches(existing, hostPort, key.Type()) {
				continue
			}
			prior = append(prior, existing)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	prior = append(prior, line)
	content := strings.Join(prior, "\n") + "\n"
	tmp := ts.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(ts.path), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, ts.path)
}

// HasDifferentKey reports whether the store already trusts a DIFFERENT
// key for this host+keytype — the distinction between a first trust and
// a re-trust, which the audit trail must carry prominently (§08). An
// absent store or only-identical keys is a first trust.
func (ts *TrustStore) HasDifferentKey(hostPort string, key ssh.PublicKey) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	data, err := os.ReadFile(ts.path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || strings.HasPrefix(fields[0], "@") {
			continue
		}
		if fields[0] != hostPort || fields[1] != key.Type() {
			continue
		}
		existing, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			continue
		}
		if !bytes.Equal(existing.Marshal(), key.Marshal()) {
			return true
		}
	}
	return false
}

// TrustEntry is one plain known_hosts line projected for the operator:
// where, what type, and the fingerprint they verified. The key material
// itself is a public key — not sensitive — but the fingerprint is the
// operator-meaningful identity, so it is what the surface carries.
type TrustEntry struct {
	HostPort    string `json:"host_port"`
	KeyType     string `json:"key_type"`
	Fingerprint string `json:"fingerprint"`
}

// List projects every plain entry in the store. Hashed, wildcard,
// marker, and comment lines are outside this surface — the second
// return counts them so a listing never silently underrepresents the
// file the operator could inspect by hand.
func (ts *TrustStore) List() ([]TrustEntry, int, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	out := []TrustEntry{}
	nonstandard := 0
	data, err := os.ReadFile(ts.path)
	if errors.Is(err, os.ErrNotExist) {
		return out, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || strings.HasPrefix(fields[0], "@") ||
			strings.HasPrefix(fields[0], "|") || strings.ContainsAny(fields[0], "*?") {
			nonstandard++
			continue
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			nonstandard++
			continue
		}
		out = append(out, TrustEntry{
			HostPort:    fields[0],
			KeyType:     key.Type(),
			Fingerprint: ssh.FingerprintSHA256(key),
		})
	}
	return out, nonstandard, nil
}

// Revoke removes every plain entry for hostPort — all key types, since
// revocation impugns the host, not one algorithm — and returns how many
// entries were removed. Zero is a truthful answer the route maps to
// host_not_trusted. The rewrite is atomic (tmp+rename), the same crash
// contract as Trust. Operator-authored hashed/wildcard/marker entries
// are never touched: they are the operator's own file craft, outside
// this surface exactly as they are outside re-trust replacement.
func (ts *TrustStore) Revoke(hostPort string) (int, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	data, err := os.ReadFile(ts.path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	kept := []string{}
	removed := 0
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		plain := len(fields) >= 3 && !strings.HasPrefix(fields[0], "@") &&
			!strings.HasPrefix(fields[0], "|") && !strings.ContainsAny(fields[0], "*?")
		if plain && fields[0] == hostPort {
			removed++
			continue
		}
		kept = append(kept, line)
	}
	if removed == 0 {
		return 0, nil
	}
	content := strings.Join(kept, "\n")
	if content != "" {
		content += "\n"
	}
	tmp := ts.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(ts.path), 0o750); err != nil {
		return 0, err
	}
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, ts.path); err != nil {
		return 0, err
	}
	return removed, nil
}

// entryMatches reports whether a known_hosts line is a plain (unhashed,
// unmarked) entry for exactly this host and key type — the shape this
// store writes. Operator-authored hashed/wildcard entries never match
// and are never silently removed by re-trust.
func entryMatches(line, hostPort, keyType string) bool {
	fields := strings.Fields(line)
	if len(fields) < 3 || strings.HasPrefix(fields[0], "@") {
		return false
	}
	return fields[0] == hostPort && fields[1] == keyType
}

func encodeKey(key ssh.PublicKey) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}
