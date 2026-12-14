// Ref: .teos/sections/15-remote-node-daemon.md — enrollment bundle encoding.
// One shell-safe ASCII string: terminu-enroll-v1.<base64url-no-pad(JSON)>.
// Decoders reject oversize input, unknown fields, wrong types, malformed
// base64url/hex, and trailing garbage — versioning evolution happens
// through the bundle prefix, never permissive parsing.
package enroll

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Prefix is the versioned bundle introducer — evolution happens here.
const Prefix = "terminu-enroll-v1."

// DefaultMaxBundleBytes is the registered TU_NODE_ENROLL_BUNDLE_MAX_KB
// default (64 KiB); both sides pass their configured cap into
// Encode/Decode, falling back to this when unset.
const DefaultMaxBundleBytes = 64 * 1024

var b64 = base64.RawURLEncoding

// TLSTrust is the exhaustive trust-mode union: webpki, ca, or pin.
// There is no insecure-off mode.
type TLSTrust struct {
	Mode       string `json:"mode"`
	CAPEM      string `json:"ca_pem,omitempty"`
	SPKISHA256 string `json:"spki_sha256,omitempty"`
}

// Bundle is the decoded enrollment payload.
type Bundle struct {
	V            int      `json:"v"`
	CentralURL   string   `json:"central_url"`
	EnrollmentID string   `json:"enrollment_id"`
	NodeID       string   `json:"node_id"`
	Secret       string   `json:"secret"`
	ExpiresAt    string   `json:"expires_at"`
	TLS          TLSTrust `json:"tls"`
}

// NewSecret generates the 32 cryptographically random bundle bytes.
func NewSecret() ([]byte, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// validID enforces the compact lowercase-hex correlation shape with prefix.
func validID(id, prefix string) bool {
	if !strings.HasPrefix(id, prefix) || len(id) != len(prefix)+16 {
		return false
	}
	_, err := hex.DecodeString(id[len(prefix):])
	return err == nil && id == strings.ToLower(id)
}

// ValidateBundle enforces every rule decoders and central agree on —
// called by both the central mint and the node parser so a malformed
// bundle can never mean two things.
func ValidateBundle(b *Bundle) error {
	if b.V != 1 {
		return fmt.Errorf("bundle v=%d unsupported", b.V)
	}
	if !validID(b.EnrollmentID, "e_") {
		return fmt.Errorf("enrollment_id %q malformed", b.EnrollmentID)
	}
	if !validID(b.NodeID, "n_") {
		return fmt.Errorf("node_id %q malformed", b.NodeID)
	}
	secret, err := b64.DecodeString(b.Secret)
	if err != nil || len(secret) != 32 {
		return fmt.Errorf("secret not 32 base64url bytes")
	}
	if _, err := time.Parse(time.RFC3339, b.ExpiresAt); err != nil {
		return fmt.Errorf("expires_at not RFC3339: %v", err)
	}
	if err := ValidateCentralURL(b.CentralURL); err != nil {
		return err
	}
	return ValidateTLS(&b.TLS)
}

// ValidateCentralURL enforces the enrollment endpoint rules: HTTPS, no
// userinfo/query/fragment, empty or root path — subpath deployment is
// out of scope rather than guessed.
func ValidateCentralURL(raw string) error {
	if !strings.HasPrefix(raw, "https://") {
		return fmt.Errorf("central_url must be https — plain-http deployments cannot enroll nodes")
	}
	rest := strings.TrimPrefix(raw, "https://")
	if strings.ContainsAny(rest, "?#") {
		return fmt.Errorf("central_url must carry no query or fragment")
	}
	if at := strings.Index(rest, "@"); at >= 0 {
		return fmt.Errorf("central_url must carry no userinfo")
	}
	path := ""
	if i := strings.Index(rest, "/"); i >= 0 {
		path = rest[i:]
	}
	if path != "" && path != "/" {
		return fmt.Errorf("central_url path %q — subpath deployment out of scope", path)
	}
	return nil
}

// ValidateTLS enforces the exhaustive trust object: exactly one mode,
// ca_pem parsing as real PEM certificates within the cap, pin as 64
// lowercase hex — opaque text is not deferred to a later TLS failure.
func ValidateTLS(t *TLSTrust) error {
	switch t.Mode {
	case "webpki":
		if t.CAPEM != "" || t.SPKISHA256 != "" {
			return fmt.Errorf("webpki mode carries no ca_pem/spki fields")
		}
	case "ca":
		if t.SPKISHA256 != "" {
			return fmt.Errorf("ca mode carries no spki_sha256")
		}
		if !validCAPEM(t.CAPEM) {
			return fmt.Errorf("ca_pem does not parse as PEM certificates")
		}
	case "pin":
		if t.CAPEM != "" {
			return fmt.Errorf("pin mode carries no ca_pem")
		}
		if len(t.SPKISHA256) != 64 || t.SPKISHA256 != strings.ToLower(t.SPKISHA256) {
			return fmt.Errorf("spki_sha256 must be 64 lowercase hex")
		}
		if _, err := hex.DecodeString(t.SPKISHA256); err != nil {
			return fmt.Errorf("spki_sha256 not hex")
		}
	default:
		return fmt.Errorf("tls mode %q unknown — no insecure-off mode exists", t.Mode)
	}
	return nil
}

func validCAPEM(pemText string) bool {
	if pemText == "" {
		return false
	}
	// structural PEM check — full x509 parse happens at TLS use; the
	// bundle contract is that opaque text never gets that far
	blocks := 0
	rest := pemText
	for {
		i := strings.Index(rest, "-----BEGIN CERTIFICATE-----")
		if i < 0 {
			break
		}
		rest = rest[i+len("-----BEGIN CERTIFICATE-----"):]
		j := strings.Index(rest, "-----END CERTIFICATE-----")
		if j < 0 {
			return false
		}
		body := strings.TrimSpace(rest[:j])
		if _, err := base64.StdEncoding.DecodeString(body); err != nil {
			// tolerate line-wrapped PEM
			compact := strings.Map(func(r rune) rune {
				if r == '\n' || r == '\r' {
					return -1
				}
				return r
			}, body)
			if _, err := base64.StdEncoding.DecodeString(compact); err != nil {
				return false
			}
		}
		blocks++
		rest = rest[j+len("-----END CERTIFICATE-----"):]
	}
	return blocks > 0
}

// Encode mints the shell-safe ASCII bundle string, enforcing the
// caller-configured cap (DefaultMaxBundleBytes when the knob is unset).
func Encode(b *Bundle, maxBytes int) (string, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBundleBytes
	}
	if err := ValidateBundle(b); err != nil {
		return "", err
	}
	buf, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	out := Prefix + b64.EncodeToString(buf)
	if len(out) > maxBytes {
		return "", fmt.Errorf("bundle %d bytes exceeds cap", len(out))
	}
	return out, nil
}

// strictBundle mirrors Bundle with exact-fields decoding — unknown keys
// are a parse failure, never tolerated drift.
type strictBundle struct {
	V            int             `json:"v"`
	CentralURL   string          `json:"central_url"`
	EnrollmentID string          `json:"enrollment_id"`
	NodeID       string          `json:"node_id"`
	Secret       string          `json:"secret"`
	ExpiresAt    string          `json:"expires_at"`
	TLS          json.RawMessage `json:"tls"`
}

// Decode parses a bundle string with strict rejection: oversize input,
// wrong prefix, malformed base64url, unknown fields, wrong types, and
// trailing garbage all fail rather than being repaired.
func Decode(text string, maxBytes int) (*Bundle, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBundleBytes
	}
	if len(text) > maxBytes {
		return nil, fmt.Errorf("bundle input %d bytes exceeds cap", len(text))
	}
	if !strings.HasPrefix(text, Prefix) {
		return nil, fmt.Errorf("bundle prefix unknown")
	}
	payload := strings.TrimPrefix(text, Prefix)
	raw, err := b64.DecodeString(payload)
	if err != nil {
		return nil, fmt.Errorf("bundle base64url malformed: %v", err)
	}
	var sb strictBundle
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sb); err != nil {
		return nil, fmt.Errorf("bundle JSON invalid: %v", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("bundle trailing garbage")
	}
	var tls TLSTrust
	tdec := json.NewDecoder(bytes.NewReader(sb.TLS))
	tdec.DisallowUnknownFields()
	if err := tdec.Decode(&tls); err != nil {
		return nil, fmt.Errorf("bundle tls object invalid: %v", err)
	}
	b := &Bundle{
		V: sb.V, CentralURL: sb.CentralURL, EnrollmentID: sb.EnrollmentID,
		NodeID: sb.NodeID, Secret: sb.Secret, ExpiresAt: sb.ExpiresAt, TLS: tls,
	}
	if err := ValidateBundle(b); err != nil {
		return nil, err
	}
	return b, nil
}
