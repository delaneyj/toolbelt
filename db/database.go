package db

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitemigration"
	"zombiezen.com/go/sqlite/sqlitex"
)

type Database struct {
	filename   string
	migrations []string
	writePool  *sqlitex.Pool
	readPool   *sqlitex.Pool
	pragmas    []string

	maxWriteBatch int
	batchMu       sync.RWMutex
	batchQueue    chan writeBatchItem
	batchDone     chan struct{}
	batchCancel   context.CancelFunc
}

type databaseOptions struct {
	filename      string
	migrations    []string
	pragmas       []string
	shouldClear   bool
	maxWriteBatch int
}

type DatabaseOption func(*databaseOptions)

const defaultDatabaseFilename = "database.sqlite"

func DatabaseWithFilename(filename string) DatabaseOption {
	return func(o *databaseOptions) {
		o.filename = filename
	}
}

func DatabaseWithMigrations(migrations []string) DatabaseOption {
	cp := append([]string(nil), migrations...)
	return func(o *databaseOptions) {
		o.migrations = cp
	}
}

func DatabaseWithPragmas(pragmas ...string) DatabaseOption {
	cp := append([]string(nil), pragmas...)
	return func(o *databaseOptions) {
		o.pragmas = cp
	}
}

func DatabaseWithShouldClear(shouldClear bool) DatabaseOption {
	return func(o *databaseOptions) {
		o.shouldClear = shouldClear
	}
}

func normalizePragma(pragma string) string {
	s := strings.TrimSpace(pragma)
	if !strings.HasPrefix(strings.ToUpper(s), "PRAGMA ") {
		s = "PRAGMA " + s
	}
	if !strings.HasSuffix(s, ";") {
		s += ";"
	}
	return s
}

type TxFn func(tx *sqlite.Conn) error

func NewDatabase(ctx context.Context, opts ...DatabaseOption) (*Database, error) {
	options := databaseOptions{}
	for _, opt := range opts {
		opt(&options)
	}

	if len(options.pragmas) == 0 {
		options.pragmas = []string{"foreign_keys = ON"}
	}

	if options.filename == "" {
		options.filename = defaultDatabaseFilename
	}

	if options.maxWriteBatch < 1 {
		options.maxWriteBatch = DefaultMaxWriteBatch
	}

	db := &Database{
		filename:      options.filename,
		migrations:    options.migrations,
		pragmas:       options.pragmas,
		maxWriteBatch: options.maxWriteBatch,
	}

	if err := db.Reset(ctx, options.shouldClear); err != nil {
		return nil, fmt.Errorf("failed to reset database: %w", err)
	}

	return db, nil
}

func (db *Database) Path() string {
	return db.filename
}

func (db *Database) WriteWithoutTx(ctx context.Context, fn TxFn) error {
	conn, err := db.writePool.Take(ctx)
	if err != nil {
		return fmt.Errorf("failed to take write connection: %w", err)
	}
	if conn == nil {
		return fmt.Errorf("could not get write connection from pool")
	}
	defer db.writePool.Put(conn)

	if err := fn(conn); err != nil {
		return fmt.Errorf("could not execute write transaction: %w", err)
	}

	return nil
}

func (db *Database) Reset(ctx context.Context, shouldClear bool) (err error) {
	if err := db.Close(); err != nil {
		return fmt.Errorf("could not close database: %w", err)
	}

	if shouldClear {
		dbFiles, err := filepath.Glob(db.filename + "*")
		if err != nil {
			return fmt.Errorf("could not glob database files: %w", err)
		}
		for _, file := range dbFiles {
			if err := os.Remove(file); err != nil {
				return fmt.Errorf("could not remove database file: %w", err)
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(db.filename), 0o755); err != nil {
		return fmt.Errorf("could not create database directory: %w", err)
	}

	uri := fmt.Sprintf("file:%s?_journal_mode=WAL&_synchronous=NORMAL", db.filename)

	db.writePool, err = sqlitex.NewPool(uri, sqlitex.PoolOptions{
		PoolSize: 1,
		PrepareConn: func(conn *sqlite.Conn) error {
			for _, pragma := range db.pragmas {
				stmt := normalizePragma(pragma)
				if err := sqlitex.ExecuteTransient(conn, stmt, nil); err != nil {
					return fmt.Errorf("apply pragma %q: %w", pragma, err)
				}
			}
			return nil
		},
	})
	if err != nil {
		return fmt.Errorf("could not open write pool: %w", err)
	}

	db.readPool, err = sqlitex.NewPool(uri, sqlitex.PoolOptions{
		PoolSize: runtime.NumCPU(),
	})
	if err != nil {
		return fmt.Errorf("could not open read pool: %w", err)
	}

	schema := sqlitemigration.Schema{Migrations: db.migrations}
	conn, err := db.writePool.Take(ctx)
	if err != nil {
		return fmt.Errorf("failed to take write connection: %w", err)
	}
	defer func() {
		if conn != nil {
			db.writePool.Put(conn)
		}
	}()

	if err := sqlitemigration.Migrate(ctx, conn, schema); err != nil {
		return fmt.Errorf("failed to migrate database: %w", err)
	}

	db.writePool.Put(conn)
	conn = nil

	batchCtx, batchCancel := context.WithCancel(context.WithoutCancel(ctx))
	queue := make(chan writeBatchItem, db.maxWriteBatch)
	done := make(chan struct{})
	db.batchMu.Lock()
	db.batchQueue = queue
	db.batchDone = done
	db.batchCancel = batchCancel
	db.batchMu.Unlock()

	go func() {
		defer close(done)

		var (
			batch = make([]writeBatchItem, 0, db.maxWriteBatch)
			errs  = make([]error, db.maxWriteBatch)
		)
		for first := range queue {
			batch = append(batch[:0], first)
		drain:
			for len(batch) < db.maxWriteBatch {
				select {
				case item, ok := <-queue:
					if !ok {
						break drain
					}
					batch = append(batch, item)
				default:
					break drain
				}
			}

			batchErr := func() error {
				conn, err := db.writePool.Take(batchCtx)
				if err != nil {
					return fmt.Errorf("failed to take write connection: %w", err)
				}
				defer db.writePool.Put(conn)

				if err := sqlitex.ExecuteTransient(conn, "BEGIN IMMEDIATE;", nil); err != nil {
					return fmt.Errorf("could not start batch transaction: %w", err)
				}

				for index := range batch {
					if err := batch[index].ctx.Err(); err != nil {
						errs[index] = err
						continue
					}

					errs[index] = func() (err error) {
						defer func() {
							if recovered := recover(); recovered != nil {
								err = fmt.Errorf("write function panicked: %v", recovered)
							}
						}()
						release := sqlitex.Save(conn)
						defer release(&err)
						return batch[index].fn(conn)
					}()

					if conn.AutocommitEnabled() {
						return ErrBatchTxEnded
					}
				}

				if err := sqlitex.ExecuteTransient(conn, "COMMIT;", nil); err != nil {
					if !conn.AutocommitEnabled() {
						if rollbackErr := sqlitex.ExecuteTransient(conn, "ROLLBACK;", nil); rollbackErr != nil {
							err = errors.Join(err, rollbackErr)
						}
					}
					return fmt.Errorf("could not commit batch transaction: %w", err)
				}

				return nil
			}()

			for index := range batch {
				err := errs[index]
				if batchErr != nil {
					err = errors.Join(batchErr, err)
				}
				batch[index].done <- err
				errs[index] = nil
				batch[index] = writeBatchItem{}
			}
		}
	}()

	return nil
}

// Close stops the write batcher and closes the pools.
// Close runs the write functions that are already queued before it closes the pools.
func (db *Database) Close() error {
	db.batchMu.Lock()
	queue, done, cancel := db.batchQueue, db.batchDone, db.batchCancel
	db.batchQueue = nil
	db.batchMu.Unlock()
	if queue != nil {
		close(queue)
		<-done
		cancel()
	}

	errs := []error{}
	if db.writePool != nil {
		errs = append(errs, db.writePool.Close())
		db.writePool = nil
	}

	if db.readPool != nil {
		errs = append(errs, db.readPool.Close())
		db.readPool = nil
	}

	return errors.Join(errs...)
}

func (db *Database) WriteTX(ctx context.Context, fn TxFn) (err error) {
	conn, err := db.writePool.Take(ctx)
	if err != nil {
		return fmt.Errorf("failed to take write connection: %w", err)
	}
	if conn == nil {
		return fmt.Errorf("could not get write connection from pool")
	}
	defer db.writePool.Put(conn)

	endFn, err := sqlitex.ImmediateTransaction(conn)
	if err != nil {
		return fmt.Errorf("could not start transaction: %w", err)
	}
	defer endFn(&err)

	if err := fn(conn); err != nil {
		return fmt.Errorf("could not execute write transaction: %w", err)
	}

	return nil
}

func (db *Database) ReadTX(ctx context.Context, fn TxFn) (err error) {
	conn, err := db.readPool.Take(ctx)
	if err != nil {
		return fmt.Errorf("failed to take read connection: %w", err)
	}
	if conn == nil {
		return fmt.Errorf("could not get read connection from pool")
	}
	defer db.readPool.Put(conn)

	endFn := sqlitex.Transaction(conn)
	defer endFn(&err)

	if err := fn(conn); err != nil {
		return fmt.Errorf("could not execute read transaction: %w", err)
	}

	return nil
}

const (
	secondsInADay      = 86400
	UnixEpochJulianDay = 2440587.5
)

var (
	JulianZeroTime = JulianDayToTime(0)
)

// TimeToJulianDay converts a time.Time into a Julian day.
func TimeToJulianDay(t time.Time) float64 {
	return float64(t.UTC().Unix())/secondsInADay + UnixEpochJulianDay
}

// JulianDayToTime converts a Julian day into a time.Time.
func JulianDayToTime(d float64) time.Time {
	return time.Unix(int64((d-UnixEpochJulianDay)*secondsInADay), 0).UTC()
}

func JulianNow() float64 {
	return TimeToJulianDay(time.Now())
}

func TimestampJulian(ts *timestamppb.Timestamp) float64 {
	return TimeToJulianDay(ts.AsTime())
}

func JulianDayToTimestamp(f float64) *timestamppb.Timestamp {
	t := JulianDayToTime(f)
	return timestamppb.New(t)
}

func StmtJulianToTimestamp(stmt *sqlite.Stmt, colName string) *timestamppb.Timestamp {
	julianDays := stmt.GetFloat(colName)
	return JulianDayToTimestamp(julianDays)
}

func StmtJulianToTime(stmt *sqlite.Stmt, colName string) time.Time {
	julianDays := stmt.GetFloat(colName)
	return JulianDayToTime(julianDays)
}

func DurationToMilliseconds(d time.Duration) int64 {
	return int64(d / time.Millisecond)
}

func MillisecondsToDuration(ms int64) time.Duration {
	return time.Duration(ms) * time.Millisecond
}

func StmtBytes(stmt *sqlite.Stmt, colName string) []byte {
	bl := stmt.GetLen(colName)
	if bl == 0 {
		return nil
	}

	buf := make([]byte, bl)
	if writtent := stmt.GetBytes(colName, buf); writtent != bl {
		return nil
	}

	return buf
}

func StmtBytesByCol(stmt *sqlite.Stmt, col int) []byte {
	bl := stmt.ColumnLen(col)
	if bl == 0 {
		return nil
	}

	buf := make([]byte, bl)
	if writtent := stmt.ColumnBytes(col, buf); writtent != bl {
		return nil
	}

	return buf
}

func MigrationsFromFS(migrationsFS embed.FS, migrationsDir string) ([]string, error) {
	migrationsFiles, err := migrationsFS.ReadDir(migrationsDir)
	if err != nil {
		return nil, fmt.Errorf("failed to read migrations directory: %w", err)
	}
	slices.SortFunc(migrationsFiles, func(a, b fs.DirEntry) int {
		return strings.Compare(a.Name(), b.Name())
	})

	migrations := make([]string, len(migrationsFiles))
	for i, file := range migrationsFiles {
		fn := filepath.Join(migrationsDir, file.Name())
		fnts := filepath.ToSlash(fn)
		f, err := migrationsFS.Open(fnts)
		if err != nil {
			return nil, fmt.Errorf("failed to open migration file: %w", err)
		}
		defer f.Close()

		content, err := io.ReadAll(f)
		if err != nil {
			return nil, fmt.Errorf("failed to read migration file: %w", err)
		}

		migrations[i] = string(content)
	}

	return migrations, nil
}
