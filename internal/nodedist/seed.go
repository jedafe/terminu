package nodedist

import (
	"syscall"

	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Layout: <dist>/<release-tag>/<artifact>, plus .sha256 sidecar and
// release.json metadata. The cache index records which releases central
// downloaded itself — everything else is operator-provisioned trust.

const (
	releaseMeta = "release.json"
	cacheIndex  = ".downloaded"
)

// SeedStatus is one release directory's verification outcome.
type SeedStatus struct {
	Release   string
	Artifacts []Artifact
	// Degraded carries honest exclusion reasons — a release whose trust
	// verification fails is unavailable, never silently trusted.
	Degraded []string
}

// VerifyDirOwnership enforces the operator-provisioned trust root: the
// distribution directory must be owned by the effective user and not
// group/world-writable. Drift is unavailability evidence.
func VerifyDirOwnership(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("distribution path is not a directory")
	}
	if st.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("distribution directory is group/world-accessible (mode %o) — write access here is the operator-provisioned trust root; tighten ownership/mode or the directory is not trusted", st.Mode().Perm())
	}
	// ownership is verified, not assumed — a foreign-owned directory at
	// permissive-for-its-owner modes must never be a trust root even
	// where permission bits happen to admit the daemon
	if stat, ok := st.Sys().(*syscall.Stat_t); ok {
		if int(stat.Uid) != os.Getuid() && int(stat.Uid) != 0 {
			return fmt.Errorf("distribution directory owned by uid %d, not the daemon user — write access here is the operator-provisioned trust root", stat.Uid)
		}
	}
	return nil
}

// scanReleaseMetadata verifies the trust layer of one release directory:
// the metadata JSON carries protocol ranges, the sidecar exists and
// agrees with the manifest digest exactly — disagreement is exclusion,
// never silent preference of either source. Byte presence/verification
// is availability, not trust: the digest authority is this metadata.
func scanReleaseMetadata(dir, release string) (SeedStatus, string) {
	st := SeedStatus{Release: release}
	base := filepath.Join(dir, release)
	metaBuf, err := os.ReadFile(filepath.Join(base, releaseMeta))
	if err != nil {
		return st, ""
	}
	var m Manifest
	if err := json.Unmarshal(metaBuf, &m); err != nil {
		return st, ""
	}
	for _, a := range m.Artifacts {
		if a.ControlProtocol.Max == 0 || a.HostProtocol.Max == 0 {
			st.Degraded = append(st.Degraded, a.Name+": metadata lacks protocol ranges")
			continue
		}
		sidecar, err := os.ReadFile(filepath.Join(base, a.Name+".sha256"))
		if err != nil {
			st.Degraded = append(st.Degraded, a.Name+": sidecar missing")
			continue
		}
		sideHash := strings.Fields(string(sidecar))
		if len(sideHash) == 0 {
			st.Degraded = append(st.Degraded, a.Name+": sidecar malformed")
			continue
		}
		if !strings.EqualFold(sideHash[0], a.SHA256) {
			st.Degraded = append(st.Degraded, a.Name+": sidecar/manifest digest disagreement")
			continue
		}
		a.Release = release
		st.Artifacts = append(st.Artifacts, a)
	}
	return st, base
}

// scanRelease verifies one release directory fully — metadata trust plus
// byte-level verification: every artifact's bytes match its sidecar
// digest exactly. Degradation is exclusion evidence, never silent trust.
func scanRelease(dir, release string) SeedStatus {
	st, base := scanReleaseMetadata(dir, release)
	if base == "" {
		st.Degraded = append(st.Degraded, "release metadata unreadable or untrusted")
		return st
	}
	// metadata-trusted artifacts verify byte-level; metadata exclusions
	// already carry their degradation evidence from the scan
	trusted := st.Artifacts
	var verified []Artifact
	for _, a := range trusted {
		sum, size, err := hashFile(filepath.Join(base, a.Name))
		if err != nil {
			st.Degraded = append(st.Degraded, a.Name+": artifact unreadable")
			continue
		}
		if size != a.Bytes {
			st.Degraded = append(st.Degraded, a.Name+": byte size mismatch")
			continue
		}
		if !strings.EqualFold(sum, a.SHA256) {
			st.Degraded = append(st.Degraded, a.Name+": digest mismatch — artifact bytes do not match the trusted sidecar")
			continue
		}
		verified = append(verified, a)
	}
	st.Artifacts = verified
	return st
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}
