package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/store"
)

// backupPattern matches only files this command writes, so pruning never
// touches anything else an operator keeps in the directory.
var backupPattern = regexp.MustCompile(`^concordia-\d{8}-\d{6}\.db$`)

// backupName is UTC so names sort chronologically and never repeat across a
// DST change.
func backupName(t time.Time) string {
	return "concordia-" + t.UTC().Format("20060102-150405") + ".db"
}

// backupDir is where snapshots go by default: under the systemd state
// directory in production, beside the database in a dev checkout.
func backupDir(cfg *config.Config) string {
	if d := os.Getenv("STATE_DIRECTORY"); d != "" {
		return filepath.Join(d, "backups")
	}
	return filepath.Join(filepath.Dir(cfg.Server.Database), "backups")
}

func runBackup(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	configPath := fs.String("config", "config.toml", "path to the TOML config file")
	out := fs.String("out", "", "directory for snapshots (default: <state dir>/backups)")
	keep := fs.Int("keep", 7, "number of snapshots to keep; older ones are deleted")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keep < 1 {
		return fmt.Errorf("--keep must be at least 1")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	// store.Open would create an empty database, and a backup of nothing
	// would then rotate out real ones.
	if _, err := os.Stat(cfg.Server.Database); err != nil {
		return fmt.Errorf("database %s: %w", cfg.Server.Database, err)
	}

	dir := *out
	if dir == "" {
		dir = backupDir(cfg)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating backup dir: %w", err)
	}

	st, err := store.Open(ctx, cfg.Server.Database)
	if err != nil {
		return err
	}
	defer st.Close()

	dst := filepath.Join(dir, backupName(time.Now()))
	start := time.Now()
	if err := st.Snapshot(ctx, dst); err != nil {
		return err
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return err
	}
	log.Info("backup written", "path", dst, "bytes", fi.Size(), "took", time.Since(start).Round(time.Millisecond).String())

	removed, err := pruneBackups(dir, *keep)
	for _, name := range removed {
		log.Info("old backup removed", "path", filepath.Join(dir, name))
	}
	return err
}

// pruneBackups deletes all but the newest keep snapshots in dir and returns
// the names it removed. Only names matching backupPattern are considered.
func pruneBackups(dir string, keep int) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("listing backups: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && backupPattern.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	slices.Reverse(names)
	if len(names) <= keep {
		return nil, nil
	}

	var removed []string
	var errs []error
	for _, name := range names[keep:] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, name)
	}
	return removed, errors.Join(errs...)
}
