package files

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The AWS-published signature test suite vectors (mirrored in botocore's
// tests/unit/auth/aws4_testsuite, Apache-2.0). Credentials and timestamp
// are the suite's fixed inputs; the canonical request and final
// Authorization header must match byte-for-byte — signing correctness is
// cryptographic, not approximate.
var sigv4Vectors = []struct {
	name          string
	method        string
	path          string
	rawQuery      string
	payloadHash   string
	canonicalReq  string
	expectedAuthz string
}{
	{
		name:          "get-vanilla",
		method:        "GET",
		path:          "/",
		payloadHash:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		canonicalReq:  "GET\n/\n\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		expectedAuthz: "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31",
	},
	{
		name:          "get-vanilla-empty-query-key",
		method:        "GET",
		path:          "/",
		rawQuery:      "Param1=value1",
		payloadHash:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		canonicalReq:  "GET\n/\nParam1=value1\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		expectedAuthz: "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=a67d582fa61cc504c4bae71f336f98b97f1ea3c7a6bfe1b6e45aec72011b9aeb",
	},
	{
		name:          "get-vanilla-query-order-key-case",
		method:        "GET",
		path:          "/",
		rawQuery:      "Param2=value2&Param1=value1",
		payloadHash:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		canonicalReq:  "GET\n/\nParam1=value1&Param2=value2\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		expectedAuthz: "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500",
	},
	{
		name:          "get-unreserved",
		method:        "GET",
		path:          "/-._~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz",
		payloadHash:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		canonicalReq:  "GET\n/-._~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz\n\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		expectedAuthz: "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=07ef7494c76fa4850883e2b006601f940f8a34d404d0cfa977f52a65bbf5f24f",
	},
	{
		name:          "get-utf8",
		method:        "GET",
		path:          "/ሴ",
		payloadHash:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		canonicalReq:  "GET\n/%E1%88%B4\n\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		expectedAuthz: "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=8318018e0b0f223aa2bbf98705b62bb787dc9c0e678f255a891fd03141be5d85",
	},
	{
		name:          "post-vanilla",
		method:        "POST",
		path:          "/",
		payloadHash:   "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		canonicalReq:  "POST\n/\n\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		expectedAuthz: "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5da7c1a2acd57cee7505fc6676e4e544621c30862966e37dddb68e92efbe5d6b",
	},
}

func TestSigV4AWSPublishedVectors(t *testing.T) {
	creds := sigv4Credentials{
		accessKey: "AKIDEXAMPLE",
		secretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY",
		region:    "us-east-1",
	}
	stamp := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	for _, v := range sigv4Vectors {
		t.Run(v.name, func(t *testing.T) {
			u, err := url.Parse("https://example.amazonaws.com" + v.path)
			if err != nil {
				t.Fatalf("url: %v", err)
			}
			u.RawQuery = v.rawQuery
			req := &http.Request{Method: v.method, URL: u, Header: http.Header{}}
			creq, _, _, _, _ := creds.signingParts(req, v.payloadHash, stamp, "service", false)
			if creq != v.canonicalReq {
				t.Fatalf("canonical request mismatch:\n--- got ---\n%s\n--- want ---\n%s", creq, v.canonicalReq)
			}
			creds.signService(req, v.payloadHash, stamp, "service", false)
			if got := req.Header.Get("Authorization"); got != v.expectedAuthz {
				t.Fatalf("authorization mismatch:\n got: %s\nwant: %s", got, v.expectedAuthz)
			}
		})
	}
}

func TestSignServiceIncludesOperationalAmzHeaders(t *testing.T) {
	// AWS rejects requests carrying unsigned x-amz- headers — the copy
	// operation's x-amz-copy-source must appear in SignedHeaders or real
	// S3 answers 403 for every rename.
	creds := sigv4Credentials{accessKey: "AKID", secretKey: "SECRET", region: "us-east-1"}
	u, _ := url.Parse("https://s3.example.com/b/k")
	req := &http.Request{Method: "PUT", URL: u, Header: http.Header{}}
	req.Header.Set("X-Amz-Copy-Source", "b/src")
	creds.sign(req, emptyHash, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	authz := req.Header.Get("Authorization")
	if !strings.Contains(authz, "SignedHeaders=host;x-amz-content-sha256;x-amz-copy-source;x-amz-date") {
		t.Fatalf("copy-source unsigned — every rename would 403: %s", authz)
	}
	// Multi-value whitespace collapse shape: canonical form joins commas.
	req2 := &http.Request{Method: "PUT", URL: u, Header: http.Header{}}
	req2.Header.Add("X-Amz-Meta-X", "  spaced   out ")
	creds.sign(req2, emptyHash, time.Now())
	if !strings.Contains(req2.Header.Get("Authorization"), "x-amz-meta-x") {
		t.Fatalf("meta header unsigned")
	}
}

func TestURLEncodeShape(t *testing.T) {
	// The double-encoding guard: input is decoded form, encoded once.
	if got := uriEncode("/a b/c", true); got != "/a%20b/c" {
		t.Fatalf("space: %q", got)
	}
	if got := uriEncode("%20", false); got != "%2520" {
		t.Fatalf("percent encodes: %q", got)
	}
}
