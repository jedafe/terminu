package nodeboot

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jedafe/terminu/internal/db/gen"
)

// genCreateProfile builds the minimal profile row params.
func genCreateProfile(host string, port int) gen.CreateSSHProfileParams {
	return gen.CreateSSHProfileParams{
		Name: "test", Host: host, Port: int64(port), User: "root",
		AuthKind: "password", Shell: "sh",
	}
}

// seedEnrollment inserts one enrollment row in the exact live/dead
// state the proof rules consume.
func seedEnrollment(t *testing.T, o *Orchestrator, id string, revoked, consumed bool) {
	t.Helper()
	expiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	_, err := o.q.CreateNodeEnrollment(context.Background(), gen.CreateNodeEnrollmentParams{
		ID: id, CandidateNodeID: "n_seed", CentralUrl: "https://central",
		SecretDigest: "x", TlsMode: "webpki", Delivery: "manual",
		CreatedBy: "test", ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if revoked {
		if _, err := o.q.RevokeNodeEnrollment(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	if consumed {
		if _, err := o.q.ConsumeNodeEnrollment(context.Background(), gen.ConsumeNodeEnrollmentParams{
			ConsumedKeyFingerprint: sql.NullString{String: "fp", Valid: true}, ID: id,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// statDir verifies a relative directory exists inside the scratch root.
func statDir(root, rel string) (bool, error) {
	st, err := os.Stat(filepath.Join(root, rel))
	if err != nil {
		return false, err
	}
	if !st.IsDir() {
		return false, os.ErrInvalid
	}
	return true, nil
}
