package nodedist

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Store is the central artifact-distribution surface.
type Store struct {
	Dir           string
	BaseURL       string
	MaxDownloaded int
	// TLSConfig is test-only injection — production pins nothing here
	// because distribution trust is the digest hierarchy, not transport.
	TLSConfig *tls.Config

	// downloadMu serializes download+index mutation: concurrent
	// acquisitions for different releases otherwise last-writer-win the
	// index, and a lost entry is never evicted — it reads as operator-
	// provisioned forever, a slow unbounded leak.
	downloadMu sync.Mutex
}

var (
	// ErrUnavailable means no trusted digest exists for the requested
	// version — dev build without a seed, unknown release, or verification
	// failure. Assisted operations must refuse, never invent trust.
	ErrUnavailable = errors.New("artifact unavailable: no trusted digest for the requested version")
	// ErrDistUntrusted means the distribution directory itself fails the
	// ownership/mode trust-root check.
	ErrDistUntrusted = errors.New("distribution directory fails trust-root verification")
)

// New validates the distribution root once — a malformed base URL is a
// configuration failure, never something discovered mid-operation.
func New(dir, baseURL string, maxDownloaded int) (*Store, error) {
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("distribution base must be HTTPS without userinfo, query, or fragment: %q", baseURL)
	}
	if maxDownloaded <= 0 {
		maxDownloaded = 10
	}
	return &Store{Dir: dir, BaseURL: strings.TrimSuffix(baseURL, "/"), MaxDownloaded: maxDownloaded}, nil
}

// trustedIndex records which releases central downloaded itself — the
// eviction discipline applies only to those; everything else in the
// directory is operator-provisioned and never auto-evicted.
func (s *Store) loadIndex() (map[string]bool, error) {
	buf, err := os.ReadFile(filepath.Join(s.Dir, cacheIndex))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []string
	if err := json.Unmarshal(buf, &list); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range list {
		out[r] = true
	}
	return out, nil
}

func (s *Store) saveIndex(idx map[string]bool) error {
	list := []string{}
	for r := range idx {
		list = append(list, r)
	}
	sort.Strings(list)
	buf, err := json.Marshal(list)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, cacheIndex+".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(s.Dir, cacheIndex))
}

// scanAll verifies every release directory present, partitioning
// operator-seeded from central-downloaded by the index.
func (s *Store) scanAll() (seeds []SeedStatus, err error) {
	if err := VerifyDirOwnership(s.Dir); err != nil {
		return nil, ErrDistUntrusted
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		seeds = append(seeds, scanRelease(s.Dir, e.Name()))
	}
	return seeds, nil
}

// ListArtifacts is the API projection: trusted artifact metadata from
// every available source — embedded manifest first (the exact central
// release), then verified cache/seed contents. Never artifact bytes.
func (s *Store) ListArtifacts() ([]Artifact, []string, error) {
	var out []Artifact
	var degraded []string
	embedded, err := Embedded()
	if err != nil {
		return nil, nil, err
	}
	embeddedNames := map[string]bool{}
	if embedded.Release != "" {
		for _, a := range embedded.Artifacts {
			a.Release = embedded.Release
			out = append(out, a)
			embeddedNames[a.Name+"@"+embedded.Release] = true
		}
	}
	if err := VerifyDirOwnership(s.Dir); err == nil {
		seeds, err := s.scanAll()
		if err == nil {
			for _, seed := range seeds {
				degraded = append(degraded, seed.Degraded...)
				for _, a := range seed.Artifacts {
					if embeddedNames[a.Name+"@"+seed.Release] {
						continue // embedded truth for the same release wins
					}
					out = append(out, a)
				}
			}
		}
	} else {
		degraded = append(degraded, "distribution directory unavailable: "+ErrDistUntrusted.Error())
	}
	return out, degraded, nil
}
