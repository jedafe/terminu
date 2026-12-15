// TLS trust-mode construction — the exhaustive webpki/ca/pin union.
// There is no insecure-off mode; pin mode pins the certificate
// SubjectPublicKeyInfo SHA256 so routine renewal with the same key does
// not invalidate trust, and skips hostname verification because the pin
// itself is the endpoint identity.
package nclient

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/url"

	"github.com/jedafe/terminu/internal/node/enroll"
)

// tlsConfig builds the client TLS configuration for one trust object.
func tlsConfig(centralURL string, trust enroll.TLSTrust) (*tls.Config, error) {
	host, err := urlHost(centralURL)
	if err != nil {
		return nil, err
	}
	switch trust.Mode {
	case "webpki":
		return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}, nil
	case "ca":
		pool := x509.NewCertPool()
		rest := []byte(trust.CAPEM)
		certs := 0
		for {
			var block *pem.Block
			block, rest = pem.Decode(rest)
			if block == nil {
				break
			}
			if block.Type == "CERTIFICATE" {
				if !pool.AppendCertsFromPEM(pem.EncodeToMemory(block)) {
					return nil, fmt.Errorf("ca_pem certificate unparsable")
				}
				certs++
			}
		}
		if certs == 0 {
			return nil, fmt.Errorf("ca_pem carries no certificates")
		}
		return &tls.Config{ServerName: host, RootCAs: pool, MinVersion: tls.VersionTLS12}, nil
	case "pin":
		pin, err := hex.DecodeString(trust.SPKISHA256)
		if err != nil || len(pin) != 32 {
			return nil, fmt.Errorf("pin spki digest malformed")
		}
		// pin mode verifies the leaf SPKI manually — chain trust and
		// validity-period checking are both replaced: the pin is itself
		// the stronger identity assertion, and expiry is chain-hygiene
		// machinery that means nothing against a pinned key
		return &tls.Config{
			InsecureSkipVerify: true, // chain verification replaced by pin check below
			MinVersion:         tls.VersionTLS12,
			VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				if len(rawCerts) == 0 {
					return fmt.Errorf("no peer certificate")
				}
				leaf, err := x509.ParseCertificate(rawCerts[0])
				if err != nil {
					return fmt.Errorf("peer certificate unparsable: %w", err)
				}
				sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
				if hex.EncodeToString(sum[:]) != trust.SPKISHA256 {
					return fmt.Errorf("spki pin mismatch — endpoint identity changed or attacker; re-enrollment required")
				}
				return nil
			},
		}, nil
	default:
		return nil, fmt.Errorf("tls mode %q unknown — no insecure-off mode exists", trust.Mode)
	}
}

func urlHost(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("central url host empty")
	}
	return host, nil
}
