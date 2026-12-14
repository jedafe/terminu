package enroll

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func validBundle() *Bundle {
	return &Bundle{
		V:            1,
		CentralURL:   "https://shell.example.com",
		EnrollmentID: "e_0123456789abcdef",
		NodeID:       "n_0123456789abcdef",
		Secret:       base64.RawURLEncoding.EncodeToString(make([]byte, 32)),
		ExpiresAt:    time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		TLS:          TLSTrust{Mode: "webpki"},
	}
}

func TestRoundTrip(t *testing.T) {
	text, err := Encode(validBundle(), 0)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !strings.HasPrefix(text, Prefix) {
		t.Fatalf("missing prefix")
	}
	for _, r := range text {
		if r > 127 || r == ' ' || r == '\'' || r == '"' {
			t.Fatalf("not shell-safe ASCII: %q", r)
		}
	}
	b, err := Decode(text, 0)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if b.NodeID != "n_0123456789abcdef" || b.TLS.Mode != "webpki" {
		t.Fatalf("round trip mismatch: %+v", b)
	}
}

func TestStrictRejections(t *testing.T) {
	good, _ := Encode(validBundle(), 0)
	cases := map[string]string{
		"wrong prefix":  "terminu-enroll-v2." + strings.TrimPrefix(good, Prefix),
		"trailing text": good + "xx==garbage",
		"spaces":        " " + good,
	}
	for name, text := range cases {
		if _, err := Decode(text, 0); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	// unknown field inside JSON
	b := validBundle()
	text, _ := Encode(b, 0)
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(text, Prefix))
	injected := strings.Replace(string(raw), `"v":1`, `"v":1,"evil":true`, 1)
	evil := Prefix + base64.RawURLEncoding.EncodeToString([]byte(injected))
	if _, err := Decode(evil, 0); err == nil {
		t.Fatalf("unknown field accepted")
	}
	// bad shapes
	for name, mutate := range map[string]func(*Bundle){
		"http url":       func(b *Bundle) { b.CentralURL = "http://x" },
		"subpath":        func(b *Bundle) { b.CentralURL = "https://x/sub" },
		"userinfo":       func(b *Bundle) { b.CentralURL = "https://u@x" },
		"query":          func(b *Bundle) { b.CentralURL = "https://x?q=1" },
		"bad node id":    func(b *Bundle) { b.NodeID = "n_short" },
		"upper hex id":   func(b *Bundle) { b.NodeID = "n_0123456789ABCDEF" },
		"bad secret":     func(b *Bundle) { b.Secret = "aa" },
		"bad expiry":     func(b *Bundle) { b.ExpiresAt = "tomorrow" },
		"ca in webpki":   func(b *Bundle) { b.TLS.CAPEM = "x" },
		"bad pin":        func(b *Bundle) { b.TLS = TLSTrust{Mode: "pin", SPKISHA256: "zz"} },
		"unknown mode":   func(b *Bundle) { b.TLS = TLSTrust{Mode: "insecure"} },
		"ca missing pem": func(b *Bundle) { b.TLS = TLSTrust{Mode: "ca"} },
	} {
		bad := validBundle()
		mutate(bad)
		if _, err := Encode(bad, 0); err == nil {
			t.Fatalf("%s: encode accepted invalid bundle", name)
		}
	}
}

func TestCAPEMValidation(t *testing.T) {
	pem := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"
	b := validBundle()
	b.TLS = TLSTrust{Mode: "ca", CAPEM: pem}
	if _, err := Encode(b, 0); err != nil {
		t.Fatalf("valid ca pem rejected: %v", err)
	}
	b.TLS = TLSTrust{Mode: "ca", CAPEM: "not pem at all"}
	if _, err := Encode(b, 0); err == nil {
		t.Fatalf("opaque pem accepted")
	}
}
