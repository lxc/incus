package ovn

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"
	ovsdbClient "github.com/ovn-kubernetes/libovsdb/client"
	ovsdbModel "github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
)

// reconnectBackOff spaces out reconnection attempts and holds them off once the client is closed.
type reconnectBackOff struct {
	backoff.ExponentialBackOff

	closed atomic.Bool
}

// newReconnectBackOff returns the reconnection delays used by all clients.
func newReconnectBackOff() *reconnectBackOff {
	return &reconnectBackOff{
		ExponentialBackOff: backoff.ExponentialBackOff{
			InitialInterval:     100 * time.Millisecond,
			RandomizationFactor: 0.5,
			Multiplier:          2,
			MaxInterval:         5 * time.Second,
		},
	}
}

// NextBackOff returns the delay before the next reconnection attempt.
func (b *reconnectBackOff) NextBackOff() time.Duration {
	// libovsdb can't be stopped while reconnecting, wait forever instead.
	if b.closed.Load() {
		return math.MaxInt64
	}

	return b.ExponentialBackOff.NextBackOff()
}

// timeoutClient wraps a libovsdb client so operations can't wait forever for a reconnection.
type timeoutClient struct {
	ovsdbClient.Client

	name      string
	reconnect *reconnectBackOff

	mu          sync.Mutex
	unreachable bool
}

// close stops the monitor, disconnects and prevents further reconnections.
func (c *timeoutClient) close(cookie ovsdbClient.MonitorCookie) {
	c.reconnect.closed.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = c.MonitorCancel(ctx, cookie)
	c.Close()
}

// timeoutContext applies a default deadline to the context if it doesn't have one.
// Once a wait has timed out, later calls only wait briefly until one succeeds again.
func (c *timeoutClient) timeoutContext(ctx context.Context) (context.Context, context.CancelFunc) {
	_, ok := ctx.Deadline()
	if ok {
		return ctx, func() {}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.unreachable {
		return context.WithTimeout(ctx, 5*time.Second)
	}

	return context.WithTimeout(ctx, 30*time.Second)
}

// checkErr records whether the call timed out and wraps the error accordingly.
func (c *timeoutClient) checkErr(ctx context.Context, err error) error {
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)

	c.mu.Lock()
	c.unreachable = timedOut
	c.mu.Unlock()

	if !timedOut {
		return err
	}

	if err == nil {
		err = ctx.Err()
	}

	return fmt.Errorf("OVN %s database unavailable: %w", c.name, err)
}

// Get retrieves a record from the cache, waiting a bounded time for a consistent cache.
func (c *timeoutClient) Get(ctx context.Context, m ovsdbModel.Model) error {
	ctx, cancel := c.timeoutContext(ctx)
	defer cancel()

	return c.checkErr(ctx, c.Client.Get(ctx, m))
}

// List retrieves records from the cache, waiting a bounded time for a consistent cache.
func (c *timeoutClient) List(ctx context.Context, result any) error {
	ctx, cancel := c.timeoutContext(ctx)
	defer cancel()

	return c.checkErr(ctx, c.Client.List(ctx, result))
}

// Transact runs the transaction, waiting a bounded time for a connection.
func (c *timeoutClient) Transact(ctx context.Context, operations ...ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	ctx, cancel := c.timeoutContext(ctx)
	defer cancel()

	resp, err := c.Client.Transact(ctx, operations...)

	return resp, c.checkErr(ctx, err)
}
