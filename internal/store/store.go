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
		// Zero freed pages so text scrubbed by SetCalendarRedact does not
		// linger in the file.
		"&_pragma=secure_delete(ON)"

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

// DataVersion returns SQLite's PRAGMA data_version. The value changes whenever
// the database is written by a connection other than the pool this call lands
// on, which makes it a cheap cross-process change signal (the daemon polls it
// to detect a sync-once run and push an SSE update).
func (s *Store) DataVersion(ctx context.Context) (int64, error) {
	var v int64
	if err := s.db.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("store: reading data_version: %w", err)
	}
	return v, nil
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
