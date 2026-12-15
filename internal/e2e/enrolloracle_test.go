// Ref: §15 — "exchange as unauthorized without revealing which part
// failed". The 7.09 security review found the oracle: distinct messages
// for secret mismatch vs signature failure let a holder of an enrollment
// id verify secret guesses online. This test is the regression proof —
// both failure classes must be byte-identical responses.
package e2e

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/jedafe/terminu/internal/node/enroll"
)

// postRawEnroll hits the machine endpoint without the operator session
// — it is public machine surface by design.
func postRawEnroll(t *testing.T, central *centralRig, body string) (int, map[string]any) {
	t.Helper()
	res, err := central.srv.Client().Post(central.srv.URL+"/api/nodes/enroll",
		"application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer res.Body.Close()
	buf, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	_ = json.Unmarshal(buf, &out)
	return res.StatusCode, out
}

func enrollmentRequestJSON(t *testing.T, enrollmentID, nodeID, secret string, keyVersion int, sign bool) string {
	t.Helper()
	// a well-formed envelope whose secret/signature are controlled by
	// the caller — the fields must parse so the failure is exactly the
	// trust check under test, never malformed-input rejection
	pub, _, errk := ed25519.GenerateKey(rand.Reader)
	if errk != nil {
		t.Fatalf("key gen: %v", errk)
	}
	req := map[string]any{
		"v":                1,
		"enrollment_id":    enrollmentID,
		"node_id":          nodeID,
		"secret":           secret,
		"public_key":       base64.RawURLEncoding.EncodeToString(pub),
		"key_version":      keyVersion,
		"key_signature":    base64.RawURLEncoding.EncodeToString(make([]byte, 64)),
		"build":            map[string]any{"version": "t", "goos": "linux", "goarch": "amd64"},
		"control_protocol": map[string]int{"min": 1, "max": 1},
		"host_protocol":    map[string]int{"min": 1, "max": 1},
		"hostname":         "h", "os_user": "u", "boot_id": "b",
	}
	buf, _ := json.Marshal(req)
	return string(buf)
}

func TestEnrollmentOracleClosed(t *testing.T) {
	central := startCentral(t)
	bundleText := central.createEnrollment()
	bundle, err := enroll.Decode(bundleText, 64*1024)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	wrongSecret := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	// case A: correct enrollment id, wrong secret
	bodyA := enrollmentRequestJSON(t, bundle.EnrollmentID, bundle.NodeID, wrongSecret, 1, false)
	codeA, outA := postRawEnroll(t, central, bodyA)
	// case B: correct enrollment id, correct secret, invalid signature
	bodyB := enrollmentRequestJSON(t, bundle.EnrollmentID, bundle.NodeID, bundle.Secret, 1, false)
	codeB, outB := postRawEnroll(t, central, bodyB)

	if codeA != codeB {
		t.Fatalf("status divergence: bad-secret=%d bad-signature=%d — the difference verifies secret guesses", codeA, codeB)
	}
	if fmt.Sprint(outA) != fmt.Sprint(outB) {
		t.Fatalf("response divergence:\n  bad-secret:    %v\n  bad-signature: %v\n—the message difference is the oracle §15 forbids", outA, outB)
	}
	if codeA != 401 {
		t.Fatalf("both must be generic 401, got %d", codeA)
	}
}
