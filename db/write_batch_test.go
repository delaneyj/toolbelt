package db

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

func openBatchTestDatabase(tb testing.TB, ctx context.Context, pragmas ...string) *Database {
	tb.Helper()
	options := []DatabaseOption{
		DatabaseWithFilename(filepath.Join(tb.TempDir(), "batch.sqlite")),
		DatabaseWithMigrations([]string{"CREATE TABLE items (id INTEGER PRIMARY KEY, value TEXT NOT NULL);"}),
	}
	if len(pragmas) > 0 {
		options = append(options, DatabaseWithPragmas(pragmas...))
	}
	database, err := NewDatabase(ctx, options...)
	if err != nil {
		tb.Fatalf("open database: %v", err)
	}
	tb.Cleanup(func() { database.Close() })
	return database
}

func insertItem(conn *sqlite.Conn, value string) error {
	return sqlitex.Execute(conn, "INSERT INTO items (value) VALUES (?);", &sqlitex.ExecOptions{Args: []any{value}})
}

func countItems(t *testing.T, database *Database, value string) int64 {
	t.Helper()
	var count int64
	if err := database.ReadTX(t.Context(), func(conn *sqlite.Conn) error {
		return sqlitex.Execute(conn, "SELECT COUNT(*) FROM items WHERE value = ?;", &sqlitex.ExecOptions{
			Args: []any{value},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				count = stmt.ColumnInt64(0)
				return nil
			},
		})
	}); err != nil {
		t.Fatalf("count %s: %v", value, err)
	}
	return count
}

func TestWriteBatchTXIsolatesFailures(t *testing.T) {
	database := openBatchTestDatabase(t, t.Context())
	errFailure := errors.New("failure")

	const writers = 300
	var (
		wg      sync.WaitGroup
		results [writers]error
	)
	for index := range writers {
		wg.Go(func() {
			results[index] = database.WriteBatchTX(t.Context(), func(conn *sqlite.Conn) error {
				switch index % 3 {
				case 1:
					if err := insertItem(conn, "failed"); err != nil {
						return err
					}
					return errFailure
				case 2:
					if err := insertItem(conn, "panicked"); err != nil {
						return err
					}
					panic("write panic")
				default:
					return insertItem(conn, "ok")
				}
			})
		})
	}
	wg.Wait()

	for index := range writers {
		err := results[index]
		switch index % 3 {
		case 1:
			if !errors.Is(err, errFailure) {
				t.Errorf("writer %d: got %v, want failure", index, err)
			}
		case 2:
			if err == nil {
				t.Errorf("writer %d: got nil, want panic error", index)
			}
		default:
			if err != nil {
				t.Errorf("writer %d: %v", index, err)
			}
		}
	}

	if got := countItems(t, database, "ok"); got != writers/3 {
		t.Errorf("ok rows: got %d, want %d", got, writers/3)
	}
	if got := countItems(t, database, "failed"); got != 0 {
		t.Errorf("failed rows: got %d, want 0", got)
	}
	if got := countItems(t, database, "panicked"); got != 0 {
		t.Errorf("panicked rows: got %d, want 0", got)
	}
}

func TestWriteBatchTXRejectsTransactionControl(t *testing.T) {
	database := openBatchTestDatabase(t, t.Context())

	err := database.WriteBatchTX(t.Context(), func(conn *sqlite.Conn) error {
		return sqlitex.ExecuteTransient(conn, "ROLLBACK;", nil)
	})
	if !errors.Is(err, ErrBatchTxEnded) {
		t.Fatalf("got %v, want ErrBatchTxEnded", err)
	}

	if err := database.WriteBatchTX(t.Context(), func(conn *sqlite.Conn) error {
		return insertItem(conn, "after")
	}); err != nil {
		t.Fatalf("write after ended batch: %v", err)
	}
	if got := countItems(t, database, "after"); got != 1 {
		t.Errorf("after rows: got %d, want 1", got)
	}
}

func TestWriteBatchTXSkipsCanceledWrite(t *testing.T) {
	database := openBatchTestDatabase(t, t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	ran := false
	err := database.WriteBatchTX(ctx, func(conn *sqlite.Conn) error {
		ran = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if ran {
		t.Error("canceled write ran")
	}
}

func TestWriteBatchTXAfterClose(t *testing.T) {
	database := openBatchTestDatabase(t, t.Context())
	if err := database.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	err := database.WriteBatchTX(t.Context(), func(conn *sqlite.Conn) error {
		return nil
	})
	if !errors.Is(err, ErrDatabaseClosed) {
		t.Fatalf("got %v, want ErrDatabaseClosed", err)
	}
}

// The benchmarks use synchronous = FULL so that each commit does an fsync, as in a durable server.
func benchmarkWrites(b *testing.B, write func(*Database, context.Context, TxFn) error) {
	database := openBatchTestDatabase(b, b.Context(), "synchronous = FULL")
	var failures atomic.Int64
	b.SetParallelism(16)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := write(database, b.Context(), func(conn *sqlite.Conn) error {
				return insertItem(conn, "bench")
			}); err != nil {
				failures.Add(1)
			}
		}
	})
	if failures.Load() > 0 {
		b.Fatalf("%d writes failed", failures.Load())
	}
}

func BenchmarkWriteTX(b *testing.B) {
	benchmarkWrites(b, (*Database).WriteTX)
}

func BenchmarkWriteBatchTX(b *testing.B) {
	benchmarkWrites(b, (*Database).WriteBatchTX)
}
