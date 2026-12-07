package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bhaskell/Concordia/internal/model"
)

func addAccounts(t *testing.T, ctx context.Context, s *Store, from, n int) {
	t.Helper()
	for i := from; i < from+n; i++ {
		if _, err := s.UpsertAccount(ctx, model.Account{
			Person: "p", Provider: model.ProviderGoogle, DisplayName: "A",
			CredentialRef: fmt.Sprintf("ref-%d", i), Enabled: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// snapshotInfo opens a snapshot without the store's WAL pragma, so inspecting
// it does not change it.
func snapshotInfo(t *testing.T, path string) (accounts int, journal string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT count(*) FROM accounts`).Scan(&accounts); err != nil {
		t.Fatalf("reading snapshot: %v", err)
	}
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&journal); err != nil {
		t.Fatal(err)
	}
	return accounts, journal
}

func TestSnapshotWritesSelfContainedCopy(t *testing.T) {
	s, ctx := migratedStore(t)
	addAccounts(t, ctx, s, 0, 3)

	dir := t.TempDir()
	dst := filepath.Join(dir, "backup.db")
	if err := s.Snapshot(ctx, dst); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Errorf("snapshot mode = %o, want 600", mode)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("backup dir holds %v, want only backup.db (no .tmp, -wal, -shm)", names)
	}

	n, journal := snapshotInfo(t, dst)
	if n != 3 {
		t.Errorf("snapshot accounts = %d, want 3", n)
	}
	if journal != "delete" {
		t.Errorf("snapshot journal_mode = %q, want delete", journal)
	}
}

func TestSnapshotDuringWrites(t *testing.T) {
	s, ctx := migratedStore(t)
	addAccounts(t, ctx, s, 0, 10)

	var stop atomic.Bool
	var written atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1000; !stop.Load(); i++ {
			if _, err := s.UpsertAccount(ctx, model.Account{
				Person: "p", Provider: model.ProviderGoogle, DisplayName: "A",
				CredentialRef: fmt.Sprintf("w-%d", i), Enabled: true,
			}); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
			written.Add(1)
		}
	}()

	dst := filepath.Join(t.TempDir(), "backup.db")
	for range 5 {
		if err := s.Snapshot(ctx, dst); err != nil {
			t.Fatalf("Snapshot under load: %v", err)
		}
	}
	stop.Store(true)
	wg.Wait()

	n, _ := snapshotInfo(t, dst)
	if n < 10 || int64(n) > 10+written.Load() {
		t.Errorf("snapshot accounts = %d, want between 10 and %d", n, 10+written.Load())
	}
}

func TestSnapshotFailureKeepsPrevious(t *testing.T) {
	s, ctx := migratedStore(t)
	addAccounts(t, ctx, s, 0, 2)

	dst := filepath.Join(t.TempDir(), "backup.db")
	if err := s.Snapshot(ctx, dst); err != nil {
		t.Fatalf("first Snapshot: %v", err)
	}

	addAccounts(t, ctx, s, 2, 5)
	orig := verifySnapshot
	verifySnapshot = func(context.Context, string, map[string]bool) error {
		return fmt.Errorf("%w: forced", ErrSnapshotInvalid)
	}
	t.Cleanup(func() { verifySnapshot = orig })

	if err := s.Snapshot(ctx, dst); !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatalf("Snapshot err = %v, want ErrSnapshotInvalid", err)
	}
	if n, _ := snapshotInfo(t, dst); n != 2 {
		t.Errorf("previous snapshot has %d accounts, want the original 2", n)
	}
	if _, err := os.Stat(dst + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("failed snapshot left %s.tmp behind", dst)
	}
}

func TestSnapshotReplacesStaleTemp(t *testing.T) {
	s, ctx := migratedStore(t)
	dst := filepath.Join(t.TempDir(), "backup.db")
	// Left by a run that crashed mid-VACUUM.
	if err := os.WriteFile(dst+".tmp", []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Snapshot(ctx, dst); err != nil {
		t.Fatalf("Snapshot over stale temp: %v", err)
	}
}

func TestSnapshotRejectsMigrationMismatch(t *testing.T) {
	s, ctx := migratedStore(t)
	want, err := s.appliedVersions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "backup.db")
	if err := s.Snapshot(ctx, dst); err != nil {
		t.Fatal(err)
	}
	want["9999_future"] = true
	if err := verifySnapshot(ctx, dst, want); !errors.Is(err, ErrSnapshotInvalid) {
		t.Errorf("verify err = %v, want ErrSnapshotInvalid for a migration mismatch", err)
	}
}
