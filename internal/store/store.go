// Package store owns all SQLite access: connection setup, schema migrations,
// and typed queries. It returns model types, never raw rows and never provider
// types.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned by lookups that match no row.
var ErrNotFound = errors.New("store: not found")

// Store is a handle to the SQLite database.
type Store struct {
	db   *sql.DB
	path string
}

// Path is the database file path this store was opened with.
func (s *Store) Path() string { return s.path }

// Open opens (creating if needed) the SQLite database at path in WAL mode with
// foreign keys enforced and a busy timeout set. It does not run migrations;
// call Migrate for that.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("store: empty database path")
	}

	// modernc.org/sqlite takes pragmas as DSN query parameters, applied to
	// every connection in the pool.
	dsn := path + "?_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=synchronous(NORMAL)" +
		// Zero freed pages so events purged from a calendar config no longer
		// includes, and text scrubbed by SetCalendarRedact, do not linger in
		// the file.
		"&_pragma=secure_delete(ON)" +
		// BEGIN IMMEDIATE: a transaction takes the write lock up front, and
		// busy_timeout applies while it waits. A deferred transaction that
		// reads and then writes fails at once with SQLITE_BUSY when another
		// connection committed in between, and every calendar's goroutine
		// writes. WithTx is only used for writes, so nothing is lost.
		"&_txlock=immediate"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping %s: %w", path, err)
	}

	return &Store{db: db, path: path}, nil
}

// Ping verifies the database is reachable.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// ChangeSeq returns the count of committed syncs that changed stored events.
// The daemon polls it to push SSE updates, for its own syncs and for a
// separate sync-once process alike.
func (s *Store) ChangeSeq(ctx context.Context) (int64, error) {
	var v int64
	if err := s.db.QueryRowContext(ctx, `SELECT seq FROM change_seq WHERE id = 1`).Scan(&v); err != nil {
		return 0, fmt.Errorf("store: reading change_seq: %w", err)
	}
	return v, nil
}

// BumpChangeSeq records that the transaction changed stored events. It must run
// in that transaction, so the signal commits, or rolls back, with the data.
func (s *Store) BumpChangeSeq(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE change_seq SET seq = seq + 1 WHERE id = 1`); err != nil {
		return fmt.Errorf("store: bumping change_seq: %w", err)
	}
	return nil
}

// DB exposes the underlying handle for packages that run their own queries
// within the store layer's own tests. It is not for use outside internal/store.
func (s *Store) DB() *sql.DB {
	return s.db
}

// Close releases the database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

// WithTx runs fn inside a transaction, committing if it returns nil and rolling
// back otherwise. The sync path uses this so a calendar's new sync token lands
// in the same transaction as the events it describes.
func (s *Store) WithTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
