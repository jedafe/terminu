package nodedist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Acquire resolves one artifact for an assisted operation: the trusted
// digest comes from the embedded manifest, a verified cache/seed artifact
// of that exact version, or explicit operator provisioning — never from
// the download location itself. Bytes come from the verified cache when
// present; otherwise central downloads exactly <base>/<release>/<name>,
// verifies size+digest before the artifact enters the cache, and never
// executes anything. The returned file is held OPEN for the operation —
// cache eviction can never replace bytes being copied mid-operation.
type Acquired struct {
	Artifact Artifact
	File     *os.File // held open — reference-safe against eviction
	// Source records the trust provenance for audit/stage evidence:
	// embedded+cache, embedded+download, seed.
	Source string
}

func (s *Store) client() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if s.TLSConfig != nil {
		tr.TLSClientConfig = s.TLSConfig
	}
	return &http.Client{
		Transport: tr,
		// redirects are followed for transport, but the check below
		// never lets one change the expected release/name/digest —
		// and a downgrade to plain HTTP is refused outright
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" {
				return fmt.Errorf("redirect downgrades to non-HTTPS — refused")
			}
			if len(via) >= 5 {
				return fmt.Errorf("redirect chain too long")
			}
			return nil
		},
	}
}

// trustedDigest resolves the digest authority for name@release.
func (s *Store) trustedDigest(name, release string) (*Artifact, string, error) {
	embedded, err := Embedded()
	if err != nil {
		return nil, "", err
	}
	if embedded.Release == release {
		for _, a := range embedded.Artifacts {
			if a.Name == name {
				a.Release = release
				return &a, "embedded", nil
			}
		}
	}
	// cache/seed of that exact version — metadata-level trust: sidecar
	// and manifest agreement is the digest authority; byte presence is
	// availability handled by the acquisition path, not trust resolution
	if err := VerifyDirOwnership(s.Dir); err == nil {
		seed, _ := scanReleaseMetadata(s.Dir, release)
		for _, a := range seed.Artifacts {
			if a.Name == name {
				return &a, "seed", nil
			}
		}
	}
	return nil, "", ErrUnavailable
}

// Resolve exposes trusted metadata for one artifact/version — callers
// needing protocol ranges or digest facts before acquisition. Metadata
// trust is distinct from byte presence, exactly as in Acquire.
func (s *Store) Resolve(name, release string) (Artifact, error) {
	a, _, err := s.trustedDigest(name, release)
	if err != nil {
		return Artifact{}, err
	}
	return *a, nil
}

func (s *Store) Acquire(ctx context.Context, name, release string) (*Acquired, error) {
	trusted, provenance, err := s.trustedDigest(name, release)
	if err != nil {
		return nil, err
	}
	// verified cache hit — open and re-verify the exact bytes: cache
	// contents are only as trusted as their verification, and verification
	// at acquisition time is the defense against post-cache tampering
	cached := filepath.Join(s.Dir, release, name)
	if f, sum, size, err := openAndHash(cached); err == nil {
		if size == trusted.Bytes && strings.EqualFold(sum, trusted.SHA256) {
			return &Acquired{Artifact: *trusted, File: f, Source: provenance + "+cache"}, nil
		}
		f.Close()
		// tampered/corrupt cache entry is not usable — fall through to
		// download; eviction will eventually clear it
	}
	if VerifyDirOwnership(s.Dir) != nil {
		return nil, ErrDistUntrusted
	}
	// download, verification, and index mutation are one serialized
	// region — the index is the eviction truth and last-writer-wins
	// corruption is a leak, never acceptable bookkeeping drift
	s.downloadMu.Lock()
	defer s.downloadMu.Unlock()
	if err := s.download(ctx, *trusted); err != nil {
		return nil, err
	}
	f, sum, size, err := openAndHash(cached)
	if err != nil {
		return nil, fmt.Errorf("post-download verification open: %w", err)
	}
	if size != trusted.Bytes || !strings.EqualFold(sum, trusted.SHA256) {
		f.Close()
		return nil, fmt.Errorf("post-download verification failed — download did not produce the trusted digest")
	}
	idx, err := s.loadIndex()
	if err != nil {
		f.Close()
		return nil, err
	}
	idx[release] = true
	if err := s.saveIndex(idx); err != nil {
		f.Close()
		return nil, err
	}
	s.evict(idx)
	return &Acquired{Artifact: *trusted, File: f, Source: provenance + "+download"}, nil
}

func openAndHash(path string) (*os.File, string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", 0, err
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		f.Close()
		return nil, "", 0, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, "", 0, err
	}
	return f, hex.EncodeToString(h.Sum(nil)), size, nil
}

// download fetches exactly <base>/<release-tag>/<artifact-name> — never
// HTML scraping, never redirect-invented names — streaming to a
// temporary file in the same filesystem and verifying the trusted
// size/digest before atomic rename into the cache. The artifact is never
// executed locally.
func (s *Store) download(ctx context.Context, a Artifact) error {
	url := s.BaseURL + "/" + a.Release + "/" + a.Name
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return fmt.Errorf("artifact download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("artifact download: status %d", resp.StatusCode)
	}
	relDir := filepath.Join(s.Dir, a.Release)
	if err := os.MkdirAll(relDir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(relDir, a.Name+".dl-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	h := sha256.New()
	// bounded by the trusted size exactly — a larger payload is rejection
	// evidence, not a larger artifact
	size, err := io.Copy(tmp, io.TeeReader(io.LimitReader(resp.Body, a.Bytes+1), h))
	if err != nil {
		tmp.Close()
		return fmt.Errorf("artifact download read: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if size != a.Bytes {
		return fmt.Errorf("artifact size %d does not match trusted %d", size, a.Bytes)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(sum, a.SHA256) {
		return fmt.Errorf("downloaded digest does not match the trusted manifest digest")
	}
	if err := os.Chmod(tmpName, 0600); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(relDir, a.Name)); err != nil {
		return err
	}
	// central-downloaded artifacts write their own verification sidecar +
	// metadata so a later cache scan trusts them of that exact version
	if err := os.WriteFile(filepath.Join(relDir, a.Name+".sha256"),
		[]byte(a.SHA256+"  "+a.Name+"\n"), 0600); err != nil {
		return err
	}
	m := Manifest{Release: a.Release, Artifacts: []Artifact{}}
	metaPath := filepath.Join(relDir, releaseMeta)
	if buf, err := os.ReadFile(metaPath); err == nil {
		_ = json.Unmarshal(buf, &m)
	}
	found := false
	for i, ex := range m.Artifacts {
		if ex.Name == a.Name {
			m.Artifacts[i] = a
			found = true
		}
	}
	if !found {
		m.Artifacts = append(m.Artifacts, a)
	}
	buf, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(metaPath, buf, 0600)
}

// evict removes central-downloaded releases beyond the count bound —
// oldest first by directory mtime. Operator-provisioned releases are
// never auto-evicted. Reference-safety is the caller's open file, not
// eviction suppression.
func (s *Store) evict(idx map[string]bool) {
	if len(idx) <= s.MaxDownloaded {
		return
	}
	var downloaded []relEntry
	for r := range idx {
		st, err := os.Stat(filepath.Join(s.Dir, r))
		if err != nil {
			continue
		}
		downloaded = append(downloaded, relEntry{r, st.ModTime().Unix()})
	}
	sortByMod(downloaded)
	for len(downloaded) > s.MaxDownloaded {
		victim := downloaded[0]
		downloaded = downloaded[1:]
		// a release mid-use is held open by its operation — removing the
		// directory entry never affects the open file bytes on Linux
		if err := os.RemoveAll(filepath.Join(s.Dir, victim.name)); err != nil {
			return // leave the index honest — eviction is best-effort
		}
		delete(idx, victim.name)
	}
	_ = s.saveIndex(idx)
}

type relEntry struct {
	name string
	mod  int64
}

func sortByMod(rs []relEntry) {
	for i := 0; i < len(rs); i++ {
		for j := i + 1; j < len(rs); j++ {
			if rs[j].mod < rs[i].mod {
				rs[i], rs[j] = rs[j], rs[i]
			}
		}
	}
}
