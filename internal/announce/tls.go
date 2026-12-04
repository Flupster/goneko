package announce

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// TLSConfig returns the TLS settings for connecting to host. With no
// fingerprint the server's certificate is verified the usual way (a trusted
// CA, for host). With one, the certificate must have exactly that SHA-256
// fingerprint instead, which is how to trust a self-signed certificate,
// like ZNC's default one. Get it with:
//
//	openssl s_client -connect host:port </dev/null | openssl x509 -noout -fingerprint -sha256
func TLSConfig(host, fingerprint string) (*tls.Config, error) {
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if fingerprint == "" {
		return cfg, nil
	}
	want, err := parseFingerprint(fingerprint)
	if err != nil {
		return nil, err
	}
	// Skip the CA check: the pin below replaces it, and is stricter.
	cfg.InsecureSkipVerify = true
	cfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("the server sent no certificate")
		}
		got := sha256.Sum256(raw[0])
		if !bytes.Equal(got[:], want) {
			return fmt.Errorf("certificate fingerprint %s doesn't match IRC_TLS_FINGERPRINT", formatFingerprint(got[:]))
		}
		return nil
	}
	return cfg, nil
}

// parseFingerprint accepts a SHA-256 fingerprint as hex, with or without
// colons or spaces, in either case, or openssl's whole output line
// ("sha256 Fingerprint=AB:CD:...").
func parseFingerprint(s string) ([]byte, error) {
	_, after, found := strings.Cut(s, "=")
	if !found {
		after = s
	}
	clean := strings.NewReplacer(":", "", " ", "").Replace(strings.TrimSpace(after))
	b, err := hex.DecodeString(clean)
	if err != nil || len(b) != sha256.Size {
		return nil, fmt.Errorf("%q isn't a SHA-256 fingerprint (64 hex digits, colons optional)", s)
	}
	return b, nil
}

func formatFingerprint(b []byte) string {
	parts := make([]string, len(b))
	for i, c := range b {
		parts[i] = fmt.Sprintf("%02X", c)
	}
	return strings.Join(parts, ":")
}
