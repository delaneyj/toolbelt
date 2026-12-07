package db

import (
	"context"
	"errors"
)

// DefaultMaxWriteBatch is the default maximum number of write functions in one batch transaction.
const DefaultMaxWriteBatch = 4096

var (
	// ErrDatabaseClosed is returned when a write is submitted after Close.
	ErrDatabaseClosed = errors.New("database is closed")

	// ErrBatchTxEnded is returned when a write function ends the batch transaction with COMMIT or ROLLBACK.
	ErrBatchTxEnded = errors.New("write function ended the batch transaction")
)

type writeBatchItem struct {
	ctx  context.Context
	fn   TxFn
	done chan error
}

// DatabaseWithMaxWriteBatch sets the maximum number of write functions that WriteBatchTX puts into one transaction.
// A value less than 1 uses DefaultMaxWriteBatch.
func DatabaseWithMaxWriteBatch(maxWriteBatch int) DatabaseOption {
	return func(o *databaseOptions) {
		o.maxWriteBatch = maxWriteBatch
	}
}

// WriteBatchTX runs fn on the write connection in a transaction that it can share with
// write functions from other goroutines.
//
// One goroutine owns the batch loop. When it is idle, it takes the first queued function.
// It then takes all the other functions that are queued at that time, up to the maximum batch size.
// It runs all of them in one IMMEDIATE transaction and commits one time.
// Thus the commit cost (the WAL fsync) is shared by all the functions in the batch.
// Under low load a batch has one function. Under high load the batches become larger.
//
// Each fn runs in its own SAVEPOINT. If fn returns an error or panics, the batcher rolls back
// only the changes of that fn, and the other functions in the batch continue.
// WriteBatchTX returns after the batch commits. Thus a nil result means that the changes are durable
// to the level that the synchronous pragma sets.
//
// fn must not execute BEGIN, COMMIT, or ROLLBACK. fn must not keep the connection after it returns.
// If ctx is done before fn starts, fn does not run. After fn starts, the batcher does not interrupt it,
// because SQLite rolls back the full transaction when it interrupts a write statement in a transaction.
// WriteBatchTX always waits for the batch result, so the result agrees with the database.
func (db *Database) WriteBatchTX(ctx context.Context, fn TxFn) error {
	item := writeBatchItem{
		ctx:  ctx,
		fn:   fn,
		done: make(chan error, 1),
	}

	db.batchMu.RLock()
	if db.batchQueue == nil {
		db.batchMu.RUnlock()
		return ErrDatabaseClosed
	}
	select {
	case db.batchQueue <- item:
		db.batchMu.RUnlock()
	case <-ctx.Done():
		db.batchMu.RUnlock()
		return ctx.Err()
	}

	return <-item.done
}
