package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus/v7/internal/server/auth/common"
	"github.com/lxc/incus/v7/internal/server/certificate"
	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
)

// testCache returns a certificate cache seeded with the given certificates.
func testCache(certs ...*api.Certificate) *certificate.Cache {
	c := &certificate.Cache{}
	c.SetCertificates(certs)
	return c
}

// TestClassify checks that classify maps a request's details to the expected client class.
func TestClassify(t *testing.T) {
	cache := testCache(
		&api.Certificate{CertificatePut: api.CertificatePut{Type: api.CertificateTypeClient}, Fingerprint: "unrestricted"},
		&api.Certificate{CertificatePut: api.CertificatePut{Type: api.CertificateTypeClient, Restricted: true, Projects: []string{"p1"}}, Fingerprint: "restricted"},
		&api.Certificate{CertificatePut: api.CertificatePut{Type: api.CertificateTypeMetrics}, Fingerprint: "metrics"},
		&api.Certificate{CertificatePut: api.CertificatePut{Type: api.CertificateTypeMetrics, Restricted: true, Projects: []string{"p1"}}, Fingerprint: "metrics-restricted"},
	)

	rt, err := NewRouter(context.Background(), logger.Log, cache)
	require.NoError(t, err)

	cases := []struct {
		name     string
		protocol string
		username string
		expected clientClass
	}{
		{"unix", "unix", "", clientClassUnix},
		{"tls-unrestricted", api.AuthenticationMethodTLS, "unrestricted", clientClassTLS},
		{"tls-restricted", api.AuthenticationMethodTLS, "restricted", clientClassTLSRestricted},
		{"tls-metrics", api.AuthenticationMethodTLS, "metrics", clientClassTLSRestricted},
		{"tls-metrics-restricted", api.AuthenticationMethodTLS, "metrics-restricted", clientClassTLSRestricted},
		{"tls-unknown", api.AuthenticationMethodTLS, "ghost", clientClassTLSRestricted},
		{"oidc", api.AuthenticationMethodOIDC, "", clientClassOIDC},
		{"unknown", "other", "", clientClassDefault},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			details := &requestDetails{RequestDetails: common.RequestDetails{Protocol: c.protocol, Username: c.username}}
			assert.Equal(t, c.expected, rt.classify(details))
		})
	}
}

// TestClusterInternal checks that only member requests without a client behind them are treated as internal.
// Those forwarded for an untrusted client carry an address but no protocol.
func TestClusterInternal(t *testing.T) {
	cases := []struct {
		name              string
		protocol          string
		forwardedProtocol string
		forwardedAddress  string
		expected          bool
		untrusted         bool
	}{
		{"unix", "unix", "", "", false, false},
		{"tls", api.AuthenticationMethodTLS, "", "", false, false},
		{"cluster", "cluster", "", "", true, false},
		{"cluster-cluster", "cluster", "cluster", "192.0.2.1:1234", true, false},
		{"cluster-untrusted", "cluster", "", "192.0.2.1:1234", false, true},
		{"cluster-unix", "cluster", "unix", "@", false, false},
		{"cluster-tls", "cluster", api.AuthenticationMethodTLS, "192.0.2.1:1234", false, false},
		{"cluster-oidc", "cluster", api.AuthenticationMethodOIDC, "192.0.2.1:1234", false, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			details := &requestDetails{RequestDetails: common.RequestDetails{Protocol: c.protocol}, forwardedProtocol: c.forwardedProtocol, forwardedAddress: c.forwardedAddress}
			assert.Equal(t, c.expected, details.isClusterInternal())
			assert.Equal(t, c.untrusted, details.isForwardedUntrusted())
		})
	}
}

// TestRootUnixRequest checks that the root user is recognized locally and through another cluster member.
func TestRootUnixRequest(t *testing.T) {
	cases := []struct {
		name              string
		protocol          string
		forwardedProtocol string
		key               request.CtxKey
		expected          bool
	}{
		{"unix-root", "unix", "", request.CtxUnixIsRoot, true},
		{"unix-forwarded-flag", "unix", "", request.CtxForwardedUnixIsRoot, false},
		{"cluster-unix-root", "cluster", "unix", request.CtxForwardedUnixIsRoot, true},
		{"cluster-unix-local-flag", "cluster", "unix", request.CtxUnixIsRoot, false},
		{"cluster-tls", "cluster", api.AuthenticationMethodTLS, request.CtxForwardedUnixIsRoot, false},
		{"tls", api.AuthenticationMethodTLS, "", request.CtxUnixIsRoot, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/1.0", nil)
			r = r.WithContext(context.WithValue(r.Context(), c.key, true))

			details := &requestDetails{RequestDetails: common.RequestDetails{Protocol: c.protocol}, forwardedProtocol: c.forwardedProtocol}
			assert.Equal(t, c.expected, isRootUnixRequest(r, details))
		})
	}
}

// TestClassifyUnknownCertificate checks that a fingerprint absent from the trust store only
// classifies as unrestricted when it could have been trusted through the CA.
func TestClassifyUnknownCertificate(t *testing.T) {
	cases := []struct {
		name          string
		trustCA       bool
		serverCA      bool
		expectedClass clientClass
		canEdit       bool
	}{
		{"no-ca", false, false, clientClassTLSRestricted, false},
		{"trust-only", true, false, clientClassTLSRestricted, false},
		{"ca-only", false, true, clientClassTLSRestricted, false},
		{"ca-trusted", true, true, clientClassTLS, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("INCUS_DIR", dir)
			if c.serverCA {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "server.ca"), []byte("ca"), 0o600))
			}

			rt, err := NewRouter(context.Background(), logger.Log, testCache())
			require.NoError(t, err)

			err = rt.Configure(nil, nil, c.trustCA)
			require.NoError(t, err)

			details := &requestDetails{RequestDetails: common.RequestDetails{Protocol: api.AuthenticationMethodTLS, Username: "ghost"}}
			assert.Equal(t, c.expectedClass, rt.classify(details))

			ctx := context.WithValue(context.Background(), request.CtxUsername, "ghost")
			ctx = context.WithValue(ctx, request.CtxProtocol, api.AuthenticationMethodTLS)
			r, err := http.NewRequestWithContext(ctx, http.MethodPatch, "/1.0", nil)
			require.NoError(t, err)

			err = rt.CheckPermission(ctx, r, ObjectServer(), EntitlementCanEdit)
			if c.canEdit {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

// TestFanout checks that fanout invokes fn once per loaded driver and joins their errors.
func TestFanout(t *testing.T) {
	rt, err := NewRouter(context.Background(), logger.Log, &certificate.Cache{})
	require.NoError(t, err)

	drivers := rt.state.Load().drivers

	// fn runs once for every loaded driver; no errors joins to nil.
	var count int
	err = rt.fanout(func(a Authorizer) error {
		count++
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, len(drivers), count)

	// Errors returned by drivers are joined into the result.
	boom := errors.New("boom")
	err = rt.fanout(func(a Authorizer) error { return boom })
	require.Error(t, err)
	assert.ErrorIs(t, err, boom)
}
