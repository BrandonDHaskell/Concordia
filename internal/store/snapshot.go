package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
)

// ErrSnapshotInvalid is returned when a freshly written snapshot fails
// verification. The previous file at the destination, if any, is untouched.
var ErrSnapshotInvalid = errors.New("store: snapshot failed verification")

// Snapshot writes a consistent copy of the live database to dst with VACUUM
// INTO, which reads one transaction's view while the daemon keeps writing. The
// output is a single rollback-journal file, not WAL, so nothing travels beside
// it. The copy is built under a temporary name, checked with integrity_check
// and against the source's applied migrations, fsynced, and only then renamed
// over dst. A failure at any step leaves dst as it was. The file is created 0600 because
// it holds every stored event.
func (s *Store) Snapshot(ctx context.Context, dst string) error {
	tmp := dst + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("store: clearing stale %s: %w", tmp, err)
	}
	// VACUUM INTO accepts an existing empty file, so creating it first fixes
	// the mode instead of inheriting the process umask.
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("store: creating %s: %w", tmp, err)
	}
	f.Close()

	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp)
		}
	}()

	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return fmt.Errorf("store: VACUUM INTO %s: %w", tmp, err)
	}

	want, err := s.appliedVersions(ctx)
	if err != nil {
		return err
	}
	if err := verifySnapshot(ctx, tmp, want); err != nil {
		return err
	}

	if err := syncFile(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("store: renaming snapshot into place: %w", err)
	}
	ok = true
	return syncFile(filepath.Dir(dst))
}

// verifySnapshot opens the copy on its own and checks its integrity and
// migrations. It is a package variable so tests can force a failure.
var verifySnapshot = func(ctx context.Context, path string, want map[string]bool) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return fmt.Errorf("store: opening snapshot: %w", err)
	}
	defer db.Close()

	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&result); err != nil {
		return fmt.Errorf("store: snapshot integrity_check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("%w: integrity_check: %s", ErrSnapshotInvalid, result)
	}

	got, err := (&Store{db: db}).appliedVersions(ctx)
	if err != nil {
		return fmt.Errorf("store: snapshot migrations: %w", err)
	}
	if !maps.Equal(got, want) {
		return fmt.Errorf("%w: has %d migrations, source has %d", ErrSnapshotInvalid, len(got), len(want))
	}
	return nil
}

func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("store: opening %s to sync: %w", path, err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("store: syncing %s: %w", path, err)
	}
	return nil
}
