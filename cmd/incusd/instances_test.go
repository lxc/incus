package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	clusterRequest "github.com/lxc/incus/v7/internal/server/cluster/request"
	"github.com/lxc/incus/v7/internal/server/request"
	"github.com/lxc/incus/v7/shared/api"
)

func TestInstanceLimiterTurns(t *testing.T) {
	limiter := newInstanceLimiter(1)
	limiter.acquire("big")

	granted := make(chan string)
	queue := func(project string, count int) {
		for range count {
			go func() {
				limiter.acquire(project)
				granted <- project
			}()
		}

		assert.Eventually(t, func() bool {
			limiter.mu.Lock()
			defer limiter.mu.Unlock()

			return len(limiter.waiters[project]) == count
		}, 5*time.Second, time.Millisecond)
	}

	queue("big", 3)
	queue("small", 2)

	// Projects alternate no matter how many actions they have queued.
	for _, project := range []string{"big", "small", "big", "small", "big"} {
		limiter.release()
		assert.Equal(t, project, <-granted)
	}

	// With nothing waiting, the slot is free again.
	limiter.release()
	limiter.acquire("other")
}

func TestMigrationClusterMoveSource(t *testing.T) {
	req := &api.InstancesPost{Name: "c1", Source: api.InstanceSource{Type: "migration", Mode: "push", Source: "c1"}}

	// Build a request as received from a cluster member, forwardedProtocol is set when it's relaying a client.
	memberRequest := func(userAgent string, forwardedProtocol string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/1.0/instances", nil)
		r.Header.Set("User-Agent", userAgent)

		ctx := context.WithValue(r.Context(), request.CtxProtocol, "cluster")
		ctx = context.WithValue(ctx, request.CtxForwardedProtocol, forwardedProtocol)

		return r.WithContext(ctx)
	}

	// A cluster member acting on its own behalf is moving the instance.
	assert.Equal(t, "c1", migrationClusterMoveSource(memberRequest(clusterRequest.UserAgentNotifier, ""), req))

	// A client's request doesn't become a move by naming a source, even when forwarded by a cluster member.
	assert.Equal(t, "", migrationClusterMoveSource(memberRequest(clusterRequest.UserAgentNotifier, api.AuthenticationMethodTLS), req))
	assert.Equal(t, "", migrationClusterMoveSource(memberRequest("incus", ""), req))
	assert.Equal(t, "", migrationClusterMoveSource(nil, req))
}
