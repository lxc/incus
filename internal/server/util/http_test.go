package util

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBearerToken(t *testing.T) {
	r := &http.Request{Header: http.Header{}}

	for header, token := range map[string]string{
		"":                   "",
		"Bearer":             "",
		"Basic token":        "",
		"Bearer token":       "token",
		"bearer token":       "token",
		"Bearer token other": "",
		"Bearer  token":      "",
	} {
		r.Header.Set("Authorization", header)
		assert.Equal(t, token, BearerToken(r), header)
	}

	// The memory used to refuse a header doesn't depend on the number of spaces in it.
	r.Header.Set("Authorization", "Bearer "+strings.Repeat(" ", 1000000)+"a")
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			BearerToken(r)
		}
	})

	assert.Less(t, result.AllocedBytesPerOp(), int64(1024))
}

// testIssueCert returns a CA certificate and its key, signed by the parent or self-signed if there is none.
func testIssueCert(t *testing.T, name string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	if parent == nil {
		parent = template
		parentKey = key
	}

	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, parentKey)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert, key
}

func TestCheckTrustStateIssuer(t *testing.T) {
	ca, caKey := testIssueCert(t, "ca", nil, nil)
	intermediate, intermediateKey := testIssueCert(t, "intermediate", ca, caKey)
	leaf, _ := testIssueCert(t, "leaf", intermediate, intermediateKey)
	direct, _ := testIssueCert(t, "direct", ca, caKey)
	decoy, _ := testIssueCert(t, "intermediate", nil, nil)
	otherCA, otherCAKey := testIssueCert(t, "ca", nil, nil)
	otherLeaf, _ := testIssueCert(t, "leaf", otherCA, otherCAKey)
	longest := append([]*x509.Certificate{leaf}, slices.Repeat([]*x509.Certificate{intermediate}, maxIssuerIntermediates)...)

	tests := []struct {
		name    string
		chain   []*x509.Certificate
		trusted bool
	}{
		{"direct", []*x509.Certificate{direct}, true},
		{"intermediate", []*x509.Certificate{leaf, intermediate}, true},
		{"missing intermediate", []*x509.Certificate{leaf}, false},
		{"other CA of the same name", []*x509.Certificate{otherLeaf, otherCA}, false},
		{"second candidate for an issuer is ignored", []*x509.Certificate{leaf, decoy, intermediate}, false},
		{"longest accepted chain", longest, true},
		{"chain too long", append(slices.Clone(longest), intermediate), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			trusted, _ := CheckTrustStateIssuer(tt.chain, map[string]x509.Certificate{"ca": *ca}, nil)
			assert.Equal(t, tt.trusted, trusted)
		})
	}
}

func ExampleListenAddresses() {
	listenAddressConfigs := []string{
		"",
		"127.0.0.1:8000",   // Valid IPv4 address with port.
		"127.0.0.1",        // Valid IPv4 address without port.
		"[127.0.0.1]",      // Valid wrapped IPv4 address without port.
		"[::1]:8000",       // Valid IPv6 address with port.
		"::1:8000",         // Valid IPv6 address without port (that might look like a port).
		"::1",              // Valid IPv6 address without port.
		"[::1]",            // Valid wrapped IPv6 address without port.
		"example.com",      // Valid hostname without port.
		"example.com:8000", // Valid hostname with port.
		"foo:8000:9000",    // Invalid host and port combination.
		":::8000",          // Invalid host and port combination.
	}

	for _, listlistenAddressConfig := range listenAddressConfigs {
		listenAddress, err := ListenAddresses(listlistenAddressConfig)
		fmt.Printf("%q: %v %v\n", listlistenAddressConfig, listenAddress, err)
	}

	// Output: "": [] <nil>
	// "127.0.0.1:8000": [127.0.0.1:8000] <nil>
	// "127.0.0.1": [127.0.0.1:8443] <nil>
	// "[127.0.0.1]": [127.0.0.1:8443] <nil>
	// "[::1]:8000": [[::1]:8000] <nil>
	// "::1:8000": [[::1:8000]:8443] <nil>
	// "::1": [[::1]:8443] <nil>
	// "[::1]": [[::1]:8443] <nil>
	// "example.com": [example.com:8443] <nil>
	// "example.com:8000": [example.com:8000] <nil>
	// "foo:8000:9000": [] address foo:8000:9000: too many colons in address
	// ":::8000": [] address :::8000: too many colons in address
}
