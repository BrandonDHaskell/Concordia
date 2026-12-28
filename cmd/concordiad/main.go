// Command concordiad is the Concordia household calendar aggregator daemon.
//
// Usage:
//
//	concordiad [-config path] [-migrate]        run the daemon (or migrate and exit)
//	concordiad auth <google|ms-graph|icloud> --account …  authorize an account
//	concordiad sync-once --account <name>       run one sync pass for an account (--full: whole window)
//	concordiad occurrences [--view …] […]       list materialized occurrences
//	concordiad backup [--out dir] [--keep 7]     snapshot the database and prune old copies
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/store"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	args := os.Args[1:]

	if len(args) > 0 {
		switch args[0] {
		case "auth":
			exitOn(log, "auth failed", runAuth(context.Background(), args[1:], log))
			return
		case "sync-once":
			exitOn(log, "sync-once failed", runSyncOnce(context.Background(), args[1:], log))
			return
		case "occurrences":
			exitOn(log, "occurrences failed", runOccurrences(context.Background(), args[1:], log))
			return
		case "backup":
			exitOn(log, "backup failed", runBackup(context.Background(), args[1:], log))
			return
		}
	}

	fs := flag.NewFlagSet("concordiad", flag.ExitOnError)
	configPath := fs.String("config", "config.toml", "path to the TOML config file")
	migrateOnly := fs.Bool("migrate", false, "apply database migrations and exit")
	_ = fs.Parse(args)

	if err := runDaemon(*configPath, *migrateOnly, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// exitOn logs and exits non-zero when err is non-nil.
func exitOn(log *slog.Logger, msg string, err error) {
	if err != nil {
		log.Error(msg, "err", err)
		os.Exit(1)
	}
}

func runDaemon(configPath string, migrateOnly bool, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	log.Info("config loaded", "path", configPath, "accounts", len(cfg.Accounts))

	st, err := store.Open(ctx, cfg.Server.Database)
	if err != nil {
		return err
	}
	defer st.Close()

	if err := st.Migrate(ctx); err != nil {
		return err
	}
	log.Info("migrations applied", "database", cfg.Server.Database)

	if migrateOnly {
		return nil
	}
	if err := syncAccountsWithConfig(ctx, cfg, st, log); err != nil {
		return err
	}
	if err := applyIncludes(ctx, cfg, st, log); err != nil {
		return err
	}

	met := newDaemonMetrics(cfg.Server.Database, backupDir(cfg), time.Now())
	srv, err := buildServer(cfg, st, log, met.reg.Handler())
	if err != nil {
		return err
	}

	// Run the HTTP server and (optionally) the sync scheduler together. If
	// either returns, cancel the other and shut down.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	tasks := map[string]func(context.Context) error{
		"http": srv.Run,
	}
	if cfg.SchedulerEnabled() {
		sched, err := buildScheduler(cfg, st, log, met)
		if err != nil {
			return err
		}
		tasks["scheduler"] = sched.Run
	} else {
		log.Info("scheduler disabled; sync manually with 'concordiad sync-once'")
	}

	errs := make(chan error, len(tasks))
	var wg sync.WaitGroup
	for name, run := range tasks {
		wg.Add(1)
		go func(name string, run func(context.Context) error) {
			defer wg.Done()
			defer cancel()
			if err := run(runCtx); err != nil {
				errs <- fmt.Errorf("%s: %w", name, err)
			}
		}(name, run)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			return err
		}
	}
	log.Info("shutdown complete")
	return nil
}
