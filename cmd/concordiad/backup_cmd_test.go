package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/store"
)

func TestBackupName(t *testing.T) {
	la, _ := time.LoadLocation("America/Los_Angeles")
	got := backupName(time.Date(2026, 12, 7, 19, 5, 9, 0, la))
	if got != "concordia-20261208-030509.db" {
		t.Errorf("backupName = %q, want the UTC stamp", got)
	}
	if !backupPattern.MatchString(got) {
		t.Errorf("backupName %q does not match backupPattern", got)
	}
}

func TestPruneBackups(t *testing.T) {
	snaps := []string{
		"concordia-20261201-030000.db",
		"concordia-20261202-030000.db",
		"concordia-20261203-030000.db",
		"concordia-20261204-030000.db",
	}
	others := []string{
		"concordia-20261101-030000.db.tmp", // in-progress snapshot
		"concordia-manual.db",
		"notes.txt",
	}
	tests := []struct {
		name        string
		keep        int
		wantRemoved []string
	}{
		{name: "keep more than present", keep: 10},
		{name: "keep exactly present", keep: 4},
		{name: "keep two newest", keep: 2, wantRemoved: snaps[:2]},
		{name: "keep one", keep: 1, wantRemoved: snaps[:3]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, n := range append(slices.Clone(snaps), others...) {
				if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			removed, err := pruneBackups(dir, tt.keep)
			if err != nil {
				t.Fatalf("pruneBackups: %v", err)
			}
			slices.Sort(removed)
			if !slices.Equal(removed, tt.wantRemoved) {
				t.Errorf("removed = %v, want %v", removed, tt.wantRemoved)
			}
			for _, n := range others {
				if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
					t.Errorf("non-snapshot %s was touched: %v", n, err)
				}
			}
		})
	}
}

func TestRunBackup(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "c.db")
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st.Close()

	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
[server]
listen = "127.0.0.1:8096"
database = "`+dbPath+`"
window_back = "60d"
window_fwd = "400d"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "backups")
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	old := "concordia-20200101-000000.db"
	if err := os.WriteFile(filepath.Join(out, old), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("STATE_DIRECTORY", "")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := runBackup(context.Background(), []string{"--config", cfgPath, "--keep", "1"}, log); err != nil {
		t.Fatalf("runBackup: %v", err)
	}

	entries, _ := os.ReadDir(out)
	if len(entries) != 1 || entries[0].Name() == old || !backupPattern.MatchString(entries[0].Name()) {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("backups = %v, want just the new snapshot (old one pruned)", names)
	}
}

func TestRunBackupMissingDatabase(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "missing.db")
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
[server]
listen = "127.0.0.1:8096"
database = "`+dbPath+`"
window_back = "60d"
window_fwd = "400d"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := runBackup(context.Background(), []string{"--config", cfgPath}, log); err == nil {
		t.Fatal("runBackup succeeded with no database")
	}
	if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
		t.Errorf("runBackup created %s", dbPath)
	}
}
