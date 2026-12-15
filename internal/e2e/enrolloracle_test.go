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
	"github.com/jedafe/terminu/internal/node/ncontrol"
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

// signedEnrollmentRequest builds a VALIDLY signed request — the caller
// controls the key, so first-pass consumption and retry scenarios are
// constructible honestly.
func signedEnrollmentRequest(t *testing.T, enrollmentID, nodeID, secret string, pub ed25519.PublicKey, priv ed25519.PrivateKey, keyVersion int) string {
	t.Helper()
	pub64 := base64.RawURLEncoding.EncodeToString(pub)
	transcript := ncontrol.EnrollTranscript(enrollmentID, nodeID, pub64, keyVersion)
	sig := ed25519.Sign(priv, []byte(transcript))
	req := map[string]any{
		"v":                1,
		"enrollment_id":    enrollmentID,
		"node_id":          nodeID,
		"secret":           secret,
		"public_key":       pub64,
		"key_version":      keyVersion,
		"key_signature":    base64.RawURLEncoding.EncodeToString(sig),
		"build":            map[string]any{"version": "t", "goos": "linux", "goarch": "amd64"},
		"control_protocol": map[string]int{"min": 1, "max": 1},
		"host_protocol":    map[string]int{"min": 1, "max": 1},
		"hostname":         "h", "os_user": "u", "boot_id": "b",
	}
	buf, _ := json.Marshal(req)
	return string(buf)
}

// Ref: §15:219 — "a different key is generic unauthorized". After a
// successful consumption, a retry carrying a DIFFERENT validly-signed
// key must be indistinguishable from every other trust failure — never
// a consumed-state oracle.
func TestEnrollmentConsumedDifferentKeyGenericUnauthorized(t *testing.T) {
	central := startCentral(t)
	bundleText := central.createEnrollment()
	bundle, err := enroll.Decode(bundleText, 64*1024)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	// first pass: valid consumption
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	body := signedEnrollmentRequest(t, bundle.EnrollmentID, bundle.NodeID, bundle.Secret, pub, priv, 1)
	code, _ := postRawEnroll(t, central, body)
	if code != 200 {
		t.Fatalf("valid first enrollment must succeed, got %d", code)
	}
	// retry with a different key — validly signed by THAT key
	pub2, priv2, _ := ed25519.GenerateKey(rand.Reader)
	body2 := signedEnrollmentRequest(t, bundle.EnrollmentID, bundle.NodeID, bundle.Secret, pub2, priv2, 1)
	code2, out2 := postRawEnroll(t, central, body2)
	if code2 != 401 {
		t.Fatalf("different-key retry must be generic 401, got %d — a distinct answer is the consumed-state oracle §15 forbids", code2)
	}
	// byte-identical to the bad-secret shape — the generic contract
	wrongSecret := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	central2 := startCentral(t)
	bundleB, _ := enroll.Decode(central2.createEnrollment(), 64*1024)
	bodyBad := enrollmentRequestJSON(t, bundleB.EnrollmentID, bundleB.NodeID, wrongSecret, 1, false)
	_, outBad := postRawEnroll(t, central2, bodyBad)
	if fmt.Sprint(out2) != fmt.Sprint(outBad) {
		t.Fatalf("different-key response %v diverges from generic unauthorized %v", out2, outBad)
	}
	// same-key retry still answers — the idempotent contract must survive
	codeSame, _ := postRawEnroll(t, central, body)
	if codeSame != 200 {
		t.Fatalf("idempotent same-key retry must still succeed, got %d", codeSame)
	}
}

// The ordering half of the oracle closure: enrollment state (expired,
// revoked) must never be observable before secret possession is proven.
// A wrong-secret probe against an expired enrollment is generic 401 —
// never the 409 that would disclose expiry by id alone.
func TestEnrollmentStateNeverLeaksPreSecret(t *testing.T) {
	central := startCentral(t)
	bundleText := central.createEnrollment()
	bundle, err := enroll.Decode(bundleText, 64*1024)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	// revoke the enrollment centrally, then probe with a wrong secret —
	// pre-fix this returned 409 node_enrollment_conflict, disclosing the
	// revocation state to anyone holding just the enrollment id
	if err := central.revokeEnrollment(bundle.EnrollmentID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	wrongSecret := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	body := enrollmentRequestJSON(t, bundle.EnrollmentID, bundle.NodeID, wrongSecret, 1, false)
	code, out := postRawEnroll(t, central, body)
	if code != 401 {
		t.Fatalf("wrong-secret probe of a revoked enrollment must be generic 401, got %d — state disclosure by id alone", code)
	}
	if msg, _ := out["error"].(map[string]any); msg != nil {
		if m, _ := msg["message"].(string); m != "unauthorized" {
			t.Fatalf("message must be the generic shape: %v", out)
		}
	}
	// control case: correct secret DOES disclose — the legitimate holder
	// may diagnose their own enrollment's state
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	bodyOK := signedEnrollmentRequest(t, bundle.EnrollmentID, bundle.NodeID, bundle.Secret, pub, priv, 1)
	codeOK, _ := postRawEnroll(t, central, bodyOK)
	if codeOK != 409 {
		t.Fatalf("correct-secret probe of a revoked enrollment must be exactly the state-disclosing 409, got %d — neither hidden nor falsely succeeding", codeOK)
	}
}
