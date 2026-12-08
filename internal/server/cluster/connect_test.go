package cluster

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/lxc/incus/v7/internal/server/request"
)

// TestSetRequestorHeaders checks that the original requestor is kept across cluster members.
func TestSetRequestorHeaders(t *testing.T) {
	cases := []struct {
		name     string
		ctx      map[request.CtxKey]any
		username string
		protocol string
		address  string
		isRoot   string
	}{
		{"untrusted", map[request.CtxKey]any{}, "", "", "192.0.2.1:1234", ""},
		{"tls", map[request.CtxKey]any{request.CtxUsername: "abc", request.CtxProtocol: "tls"}, "abc", "tls", "192.0.2.1:1234", ""},
		{"unix-root", map[request.CtxKey]any{request.CtxUsername: "root", request.CtxProtocol: "unix", request.CtxUnixIsRoot: true}, "root", "unix", "192.0.2.1:1234", "true"},
		{"cluster", map[request.CtxKey]any{request.CtxUsername: "member", request.CtxProtocol: "cluster", request.CtxForwardedAddress: "", request.CtxForwardedUsername: "", request.CtxForwardedProtocol: "", request.CtxForwardedUnixIsRoot: false}, "member", "cluster", "192.0.2.1:1234", ""},
		{"cluster-tls", map[request.CtxKey]any{request.CtxUsername: "member", request.CtxProtocol: "cluster", request.CtxForwardedAddress: "192.0.2.2:1234", request.CtxForwardedUsername: "abc", request.CtxForwardedProtocol: "tls", request.CtxForwardedUnixIsRoot: false}, "abc", "tls", "192.0.2.2:1234", ""},
		{"cluster-unix-root", map[request.CtxKey]any{request.CtxUsername: "member", request.CtxProtocol: "cluster", request.CtxForwardedAddress: "@", request.CtxForwardedUsername: "root", request.CtxForwardedProtocol: "unix", request.CtxForwardedUnixIsRoot: true}, "root", "unix", "@", "true"},
		{"cluster-untrusted", map[request.CtxKey]any{request.CtxUsername: "member", request.CtxProtocol: "cluster", request.CtxForwardedAddress: "192.0.2.2:1234", request.CtxForwardedUsername: "", request.CtxForwardedProtocol: "", request.CtxForwardedUnixIsRoot: false}, "", "", "192.0.2.2:1234", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			for k, v := range c.ctx {
				ctx = context.WithValue(ctx, k, v)
			}

			r := httptest.NewRequest(http.MethodGet, "/1.0", nil).WithContext(ctx)
			r.RemoteAddr = "192.0.2.1:1234"

			// Headers set by the requestor itself must not survive.
			req := httptest.NewRequest(http.MethodGet, "/1.0", nil)
			req.Header.Set(request.HeaderForwardedUsername, "forged")
			req.Header.Set(request.HeaderForwardedProtocol, "cluster")
			req.Header.Set(request.HeaderForwardedUnixIsRoot, "true")

			setRequestorHeaders(r, req)

			assert.Equal(t, c.username, req.Header.Get(request.HeaderForwardedUsername))
			assert.Equal(t, c.protocol, req.Header.Get(request.HeaderForwardedProtocol))
			assert.Equal(t, c.address, req.Header.Get(request.HeaderForwardedAddress))
			assert.Equal(t, c.isRoot, req.Header.Get(request.HeaderForwardedUnixIsRoot))
		})
	}
}
