package query_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/lxc/incus/v6/internal/server/db/query"
)

// Any error happening when beginning the transaction will be propagated.
func TestTransaction_BeginError(t *testing.T) {
	db := newDB(t)
	err := db.Close()
	require.NoError(t, err)

	err = query.Transaction(context.TODO(), db, func(ctx context.Context, tx *sql.Tx) error { return nil })
	assert.NotNil(t, err)
	assert.Contains(t, err.Error(), "Failed to begin transaction")
}

// Any error happening when in the transaction function will cause a rollback.
func TestTransaction_FunctionError(t *testing.T) {
	db := newDB(t)

	err := query.Transaction(context.TODO(), db, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.Exec("CREATE TABLE test (id INTEGER)")
		assert.NoError(t, err)
		return errors.New("boom")
	})
	assert.EqualError(t, err, "boom")

	tx, err := db.Begin()
	assert.NoError(t, err)

	tables, err := query.SelectStrings(context.Background(), tx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	assert.NoError(t, err)
	assert.NotContains(t, tables, "test")
}

// Return a new in-memory SQLite database.
func newDB(t *testing.T) *sql.DB {
	db, err := sql.Open("sqlite3", ":memory:")
	assert.NoError(t, err)
	return db
}

// A connection error caused by the transaction's deadline is reported as the deadline and isn't retriable.
func TestTransaction_DeadlineExceeded(t *testing.T) {
	db := newDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	err := query.Transaction(ctx, db, func(ctx context.Context, tx *sql.Tx) error {
		<-ctx.Done()
		return fmt.Errorf("Insert failed: %w", driver.ErrBadConn)
	})
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, query.IsRetriableError(err))

	// A connection lost ahead of the deadline stays retriable.
	err = query.Transaction(context.Background(), db, func(ctx context.Context, tx *sql.Tx) error {
		return fmt.Errorf("Insert failed: %w", driver.ErrBadConn)
	})
	assert.ErrorIs(t, err, driver.ErrBadConn)
	assert.True(t, query.IsRetriableError(err))
}
