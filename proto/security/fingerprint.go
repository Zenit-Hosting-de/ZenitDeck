package security

import (
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"strings"
)

const fingerprintPrefix = "sha256:"

// Fingerprint returns "sha256:<hex>" of a DER encoded certificate.
func Fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return fingerprintPrefix + hex.EncodeToString(sum[:])
}

// FingerprintMatches compares a DER certificate against an expected fingerprint in constant time.
func FingerprintMatches(der []byte, expected string) bool {
	expected = strings.ToLower(strings.TrimSpace(expected))
	if !strings.HasPrefix(expected, fingerprintPrefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(Fingerprint(der)), []byte(expected)) == 1
}

// ParseCertificatesPEM decodes all CERTIFICATE blocks of a PEM bundle.
func ParseCertificatesPEM(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, c)
	}
	if len(certs) == 0 {
		return nil, errors.New("no certificate in PEM data")
	}
	return certs, nil
}
