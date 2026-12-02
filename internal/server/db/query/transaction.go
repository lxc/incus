package query

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lxc/incus/v7/shared/logger"
)

// BeginTx begins a transaction.
func BeginTx(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		// If there is a leftover transaction let's try to rollback,
		// we'll then retry again.
		if strings.Contains(err.Error(), "cannot start a transaction within a transaction") {
			_, _ = db.Exec("ROLLBACK")
		}

		return nil, fmt.Errorf("Failed to begin transaction: %w", err)
	}

	return tx, nil
}

// Transaction executes the given function within a database transaction with a 30s context timeout.
func Transaction(ctx context.Context, db *sql.DB, f func(context.Context, *sql.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, time.Second*30)
	defer cancel()

	tx, err := BeginTx(ctx, db)
	if err != nil {
		return err
	}

	err = f(ctx, tx)
	if err != nil {
		return rollback(tx, interrupted(ctx, err))
	}

	err = tx.Commit()
	if errors.Is(err, sql.ErrTxDone) {
		// A canceled context may already have rolled the transaction back.
		ctxErr := ctx.Err()
		if ctxErr != nil {
			return fmt.Errorf("Transaction was not committed: %w", ctxErr)
		}

		err = nil // Ignore duplicate commits/rollbacks
	}

	return interrupted(ctx, err)
}

// interrupted returns the error of the transaction's context in place of the connection error it caused.
// The driver reports a statement cut short by the deadline as a bad connection, which would get retried.
func interrupted(ctx context.Context, err error) error {
	ctxErr := ctx.Err()
	if err == nil || ctxErr == nil || errors.Is(err, ctxErr) {
		return err
	}

	// A connection lost ahead of the deadline has no context error and stays retriable.
	if !errors.Is(err, driver.ErrBadConn) && !strings.Contains(err.Error(), "bad connection") {
		return err
	}

	return fmt.Errorf("Transaction interrupted: %w", ctxErr)
}

// Rollback a transaction after the given error occurred. If the rollback
// succeeds the given error is returned, otherwise a new error that wraps it
// gets generated and returned.
func rollback(tx *sql.Tx, reason error) error {
	err := Retry(context.TODO(), func(_ context.Context) error { return tx.Rollback() })
	if err != nil {
		logger.Warnf("Failed to rollback transaction after error (%v): %v", reason, err)
	}

	return reason
}
