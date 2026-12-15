package nodeboot

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"

	"github.com/jedafe/terminu/internal/conn"
)

func newOpID() string {
	buf := make([]byte, 8)
	_, _ = rand.Read(buf)
	return "op_" + hex.EncodeToString(buf)
}

func sqlNullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func sqlNullInt64(v int64) sql.NullInt64 {
	return sql.NullInt64{Int64: v, Valid: true}
}

// trustedFingerprint surfaces the trust-store fingerprint for the
// endpoint — the confirmation renders exactly this, and a profile whose
// endpoint carries no established trust cannot drive mutation.
func (o *Orchestrator) trustedFingerprint(ctx context.Context, host string, port int) (string, error) {
	ts := o.conn.TrustStore()
	if ts == nil {
		return "", fmt.Errorf("no trust store — endpoint trust cannot be evidenced")
	}
	entries, _, err := ts.List()
	if err != nil {
		return "", err
	}
	want := conn.NormalizeHostPort(host, port)
	for _, e := range entries {
		if e.HostPort == want {
			return e.Fingerprint, nil
		}
	}
	return "", fmt.Errorf("endpoint %s carries no trusted host key — trust must be established before assisted mutation", want)
}

func (o *Orchestrator) versionAvailable(version string) bool {
	if o.dist == nil {
		return false
	}
	artifacts, _, err := o.dist.ListArtifacts()
	if err != nil {
		return false
	}
	for _, a := range artifacts {
		if a.Release == version {
			return true
		}
	}
	return false
}

// defaultArtifactVersion prefers the embedded manifest release — the
// exact central build's own companion truth.
func (o *Orchestrator) defaultArtifactVersion() string {
	if o.dist == nil {
		return ""
	}
	artifacts, _, err := o.dist.ListArtifacts()
	if err != nil || len(artifacts) == 0 {
		return ""
	}
	// ListArtifacts orders embedded first — the central release itself
	return artifacts[0].Release
}

var _ = conn.QuoteArgv // quoting discipline lives at the transport boundary
