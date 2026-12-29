package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/logger"
)

func cedarTestRequest(protocol string, username string, claims map[string]any) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/1.0/instances", nil)
	ctx := context.WithValue(req.Context(), request.CtxUsername, username)
	ctx = context.WithValue(ctx, request.CtxProtocol, protocol)
	if claims != nil {
		ctx = context.WithValue(ctx, request.CtxClaims, claims)
	}

	return req.WithContext(ctx)
}

func TestCedarAuthorization(t *testing.T) {
	policy := `
permit(
  principal,
  action == Incus::Action::"can_view",
  resource in Incus::project::"default"
) when {
  context.claims has groups && context.claims.groups.contains("viewers")
};

permit(
  principal,
  action == Incus::Action::"can_edit",
  resource is Incus::instance
) when {
  resource.tags.contains("staging") &&
  context.claims has groups &&
  context.claims.groups.contains("developers")
};

permit(
  principal == Incus::Certificate::"automation",
  action,
  resource in Incus::server::"incus"
);
`

	cache := testCache(&api.Certificate{
		CertificatePut: api.CertificatePut{Name: "automation", Type: api.CertificateTypeClient},
		Fingerprint:    "fp-auto",
	})

	authorizer, err := LoadAuthorizer(
		context.Background(),
		DriverCedar,
		logger.Log,
		cache,
		WithConfig(map[string]any{
			"authorization.cedar.policy":         policy,
			"authorization.cedar.tls.identifier": "name",
		}),
		WithResourcesFunc(func() (*Resources, error) {
			return &Resources{
				ProjectObjects:  []Object{ObjectProject("default"), ObjectProject("restricted")},
				InstanceObjects: []Object{ObjectInstance("default", "c1"), ObjectInstance("default", "c2")},
				InstanceSecurityTags: map[Object][]string{
					ObjectInstance("default", "c1"): {"staging"},
				},
			}, nil
		}),
	)
	require.NoError(t, err)

	viewerReq := cedarTestRequest(api.AuthenticationMethodOIDC, "alice@example.com", map[string]any{
		"groups": []string{"viewers"},
	})
	assert.NoError(t, authorizer.CheckPermission(context.Background(), viewerReq, ObjectInstance("default", "c1"), EntitlementCanView))
	assert.Error(t, authorizer.CheckPermission(context.Background(), viewerReq, ObjectInstance("default", "c1"), EntitlementCanEdit))
	assert.Error(t, authorizer.CheckPermission(context.Background(), viewerReq, ObjectInstance("restricted", "c3"), EntitlementCanView))

	devReq := cedarTestRequest(api.AuthenticationMethodOIDC, "bob@example.com", map[string]any{
		"groups": []string{"developers"},
	})
	assert.NoError(t, authorizer.CheckPermission(context.Background(), devReq, ObjectInstance("default", "c1"), EntitlementCanEdit))
	assert.Error(t, authorizer.CheckPermission(context.Background(), devReq, ObjectInstance("default", "c2"), EntitlementCanEdit))

	// Update security tags dynamically and verify immediate effect.
	require.NoError(t, authorizer.SetInstanceSecurityTags(context.Background(), "default", "c2", []string{"staging"}))
	assert.NoError(t, authorizer.CheckPermission(context.Background(), devReq, ObjectInstance("default", "c2"), EntitlementCanEdit))

	// Verify TLS certificate name resolution.
	tlsReq := cedarTestRequest(api.AuthenticationMethodTLS, "fp-auto", nil)
	assert.NoError(t, authorizer.CheckPermission(context.Background(), tlsReq, ObjectInstance("restricted", "c3"), EntitlementCanEdit))

	// Verify GetPermissionChecker filters instances by entitlement.
	checker, err := authorizer.GetPermissionChecker(context.Background(), devReq, EntitlementCanEdit, ObjectTypeInstance)
	require.NoError(t, err)
	assert.True(t, checker(ObjectInstance("default", "c1")))
	assert.True(t, checker(ObjectInstance("default", "c2")))
	assert.False(t, checker(ObjectInstance("restricted", "c3")))
}
