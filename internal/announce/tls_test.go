package announce

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// selfSigned makes a certificate for 127.0.0.1 that no CA vouches for, like
// ZNC's default one, and returns it with its SHA-256 fingerprint in hex.
func selfSigned(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake znc"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(sum[:])
}

func runTLS(t *testing.T, fingerprint string, logs *syncBuffer) (lines <-chan line, cancel context.CancelFunc) {
	t.Helper()
	cert, _ := selfSigned(t)
	return runTLSWith(t, cert, fingerprint, logs)
}

func runTLSWith(t *testing.T, cert tls.Certificate, fingerprint string, logs *syncBuffer) (<-chan line, context.CancelFunc) {
	t.Helper()
	host, port, lines := fakeIRCServer(t, fakeServerOpts{tlsCert: &cert})
	tlsCfg, err := TLSConfig(host, fingerprint)
	require.NoError(t, err)
	irc := NewIRC(IRCConfig{
		Host: host, Port: port, Nick: "NekoNeko", Channels: []string{"#nyaannounce"},
		Password: "znc-user:znc-secret", TLS: tlsCfg,
	}, zerolog.New(logs).Level(zerolog.DebugLevel))
	irc.conn.ReconnectFreq = time.Hour // one attempt is enough to see a failure

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	go irc.Run(ctx)
	return lines, cancel
}

func TestIRC_TLSWithPinnedCertificate(t *testing.T) {
	cert, fingerprint := selfSigned(t)
	var logs syncBuffer
	// Upper case with colons, the way openssl prints it.
	pretty := strings.ToUpper(fingerprint[:2])
	for i := 2; i < len(fingerprint); i += 2 {
		pretty += ":" + strings.ToUpper(fingerprint[i:i+2])
	}
	lines, cancel := runTLSWith(t, cert, pretty, &logs)
	defer cancel()

	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	collect(t, ctx, lines, func(ls []line) bool {
		return len(ls) > 0 && ls[len(ls)-1].text == "JOIN #nyaannounce"
	})
	assert.Contains(t, logs.String(), `"tls":true`)
	// The traffic log still sees the lines inside TLS.
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), `"dir":"in","line":":fake 001 NekoNeko :welcome"`)
	}, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), `"dir":"out","line":"PASS ***"`)
}

func TestIRC_TLSRefusesTheWrongCertificate(t *testing.T) {
	var logs syncBuffer
	lines, cancel := runTLS(t, strings.Repeat("ab", 32), &logs)
	defer cancel()

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "irc connect failed") },
		5*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), "doesn't match IRC_TLS_FINGERPRINT")
	assertNothingSent(t, lines)
}

func TestIRC_TLSVerifiesTheCertificateWithoutAPin(t *testing.T) {
	var logs syncBuffer
	lines, cancel := runTLS(t, "", &logs)
	defer cancel()

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "irc connect failed") },
		5*time.Second, 10*time.Millisecond)
	assert.Contains(t, logs.String(), "certificate signed by unknown authority")
	assertNothingSent(t, lines)
}

// assertNothingSent checks the client sent no IRC lines: in particular not
// PASS, with the password, to a server it doesn't trust.
func assertNothingSent(t *testing.T, lines <-chan line) {
	t.Helper()
	select {
	case l := <-lines:
		if l.err == nil {
			t.Fatalf("client sent %q to an untrusted server", l.text)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTLSConfig_Fingerprints(t *testing.T) {
	ok := []string{
		strings.Repeat("ab", 32),
		strings.Repeat("AB:", 31) + "AB",
		strings.Repeat("ab ", 31) + "ab",
		"sha256 Fingerprint=" + strings.Repeat("AB:", 31) + "AB\n", // openssl's output as is
	}
	for _, fp := range ok {
		cfg, err := TLSConfig("znc.example", fp)
		require.NoError(t, err, fp)
		assert.True(t, cfg.InsecureSkipVerify, "the pin replaces CA verification")
		assert.NotNil(t, cfg.VerifyPeerCertificate)
	}
	for _, fp := range []string{"abcd", strings.Repeat("zz", 32), strings.Repeat("ab", 20)} {
		_, err := TLSConfig("znc.example", fp)
		assert.ErrorContains(t, err, "isn't a SHA-256 fingerprint", fp)
	}

	cfg, err := TLSConfig("znc.example", "")
	require.NoError(t, err)
	assert.False(t, cfg.InsecureSkipVerify, "without a pin, the certificate is verified")
	assert.Equal(t, "znc.example", cfg.ServerName)
	assert.Equal(t, uint16(tls.VersionTLS12), cfg.MinVersion)
}
