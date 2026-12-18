package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestChangeSeqBumpsWithTransaction(t *testing.T) {
	s, ctx := migratedStore(t)

	seq := func() int64 {
		t.Helper()
		v, err := s.ChangeSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := seq(); got != 0 {
		t.Fatalf("initial change_seq = %d, want 0", got)
	}

	inTx(t, ctx, s, func(tx *sql.Tx) error { return s.BumpChangeSeq(ctx, tx) })
	if got := seq(); got != 1 {
		t.Errorf("after commit = %d, want 1", got)
	}

	// A rolled-back sync must not signal a change.
	boom := errors.New("boom")
	err := s.WithTx(ctx, func(tx *sql.Tx) error {
		if err := s.BumpChangeSeq(ctx, tx); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("WithTx = %v, want boom", err)
	}
	if got := seq(); got != 1 {
		t.Errorf("after rollback = %d, want 1", got)
	}
}

// The daemon reads change_seq through its own handle while sync-once writes
// through another, so a bump must be visible across handles.
func TestChangeSeqVisibleAcrossHandles(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "concordia.db")
	writer, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := writer.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	reader, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	if err := writer.WithTx(ctx, func(tx *sql.Tx) error { return writer.BumpChangeSeq(ctx, tx) }); err != nil {
		t.Fatal(err)
	}
	if v, err := reader.ChangeSeq(ctx); err != nil || v != 1 {
		t.Errorf("reader ChangeSeq = %d, %v; want 1", v, err)
	}
}
