// Ref: .teos/sections/07-file-manager.md, .teos/specs/binary-size-analysis.md
// Minimal SigV4 signing over net/http — the escape hatch the binary-size
// analysis names: minio-go costs +1.66 MB of SIMD crypto assembly for a
// default-off provider, while signing is an HMAC-SHA256 chain over
// canonical requests using crypto primitives already linked for argon2.
// The signing core is proven byte-for-byte against the AWS-published
// signature test suite vectors.
package files

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
)

// sigv4Credentials carries the secret material exactly once; the values
// never appear in errors, logs, or audit rows.
type sigv4Credentials struct {
	accessKey string
	secretKey string
	region    string
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// uriEncode follows the SigV4 canonical-encoding rule: RFC 3986
// unreserved characters pass, everything else percent-encodes uppercase,
// and '/' is preserved when encoding paths. Input must be the DECODED
// form — encoding an already-escaped string encodes '%' a second time.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else if c == '/' && keepSlash {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// sign signs req in place for the s3 service. payloadHash is the hex
// sha256 of the exact body bytes — for the spooled-write design it is
// always the real hash, never UNSIGNED-PAYLOAD, so signatures remain
// honest cryptographic commitments to what was sent.
func (c sigv4Credentials) sign(req *http.Request, payloadHash string, now time.Time) {
	c.signService(req, payloadHash, now, "s3", true)
}

// signService is the service-parameterized signing core. The s3 wiring
// always signs the content hash; the AWS-published vectors exercise the
// service-generic shape without it — the canonicalization machinery
// they prove is identical either way.
func (c sigv4Credentials) signService(req *http.Request, payloadHash string, now time.Time, service string, signContentHash bool) {
	_, stringToSign, signedHeaders, scope, kSigning := c.signingParts(req, payloadHash, now, service, signContentHash)
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.accessKey, scope, signedHeaders, signature))
}

// signingParts builds the canonical request and string-to-sign exactly
// per the AWS specification, factored so the published test vectors pin
// every intermediate value byte-for-byte rather than the final signature
// alone.
func (c sigv4Credentials) signingParts(req *http.Request, payloadHash string, now time.Time, service string, signContentHash bool) (canonicalRequest, stringToSign, signedHeaderList, scope string, kSigning []byte) {
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")

	req.Header.Set("X-Amz-Date", amzDate)

	// Every x-amz-* header present in the request participates — AWS
	// rejects requests carrying unsigned x-amz- headers, so operations
	// that set their own (x-amz-copy-source notably) must be committed
	// to exactly as sent. Multi-value headers join with commas per the
	// specification; whitespace collapses to single spaces.
	headerValues := map[string]string{
		"host":       req.URL.Host,
		"x-amz-date": amzDate,
	}
	signed := []string{"host", "x-amz-date"}
	if signContentHash {
		req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	}
	for key := range req.Header {
		lk := strings.ToLower(key)
		if !strings.HasPrefix(lk, "x-amz-") {
			continue
		}
		var vals []string
		for _, v := range req.Header.Values(key) {
			vals = append(vals, strings.Join(strings.Fields(v), " "))
		}
		headerValues[lk] = strings.Join(vals, ",")
		if lk != "x-amz-date" {
			signed = append(signed, lk)
		}
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		headerValues["content-type"] = ct
		signed = append(signed, "content-type")
	}
	sort.Strings(signed)
	var canonicalHeaders strings.Builder
	for _, h := range signed {
		canonicalHeaders.WriteString(h)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(strings.TrimSpace(headerValues[h]))
		canonicalHeaders.WriteByte('\n')
	}

	// Canonical query string: keys and values encoded independently,
	// sorted by encoded key — an empty value still carries '='.
	var queryPairs []string
	for key, values := range req.URL.Query() {
		for _, v := range values {
			queryPairs = append(queryPairs, uriEncode(key, false)+"="+uriEncode(v, false))
		}
	}
	sort.Strings(queryPairs)
	canonicalQuery := strings.Join(queryPairs, "&")

	canonicalURI := uriEncode(req.URL.Path, true)
	if canonicalURI == "" {
		canonicalURI = "/"
	}

	signedHeaderList = strings.Join(signed, ";")
	canonicalRequest = strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaderList,
		payloadHash,
	}, "\n")

	scope = dateStamp + "/" + c.region + "/" + service + "/aws4_request"
	stringToSign = strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, c.region)
	kService := hmacSHA256(kRegion, service)
	kSigning = hmacSHA256(kService, "aws4_request")
	return canonicalRequest, stringToSign, signedHeaderList, scope, kSigning
}
