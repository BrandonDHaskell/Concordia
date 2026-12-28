package main

import (
	"context"
	"log/slog"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/normalize"
	"github.com/bhaskell/Concordia/internal/provider"
	"github.com/bhaskell/Concordia/internal/store"
	"github.com/bhaskell/Concordia/internal/syncer"
)

// buildScheduler assembles the background sync scheduler.
func buildScheduler(cfg *config.Config, st *store.Store, log *slog.Logger, rec syncer.Recorder) (*syncer.Scheduler, error) {
	engine, err := rulesEngine(cfg)
	if err != nil {
		return nil, err
	}
	tokStore, err := authFileTokenStore(cfg)
	if err != nil {
		return nil, err
	}

	build := func(ctx context.Context, acct model.Account) (provider.Provider, error) {
		return buildProviderFor(ctx, cfg, tokStore, acct.Provider, acct.CredentialRef)
	}

	byRef := make(map[string]config.Account, len(cfg.Accounts))
	for _, a := range cfg.ActiveAccounts() {
		byRef[a.Ref()] = a
	}
	includes := func(acct model.Account, cal model.Calendar) bool {
		a, ok := byRef[acct.CredentialRef]
		return ok && a.IncludesCalendar(cal.RemoteID, cal.DisplayName)
	}
	checker := newListingChecker(cfg, log)

	return &syncer.Scheduler{
		Store:      st,
		Provider:   build,
		Normalize:  normalize.Event,
		Rules:      engine,
		WindowBack: cfg.Server.WindowBack.Duration(),
		WindowFwd:  cfg.Server.WindowFwd.Duration(),
		Config: syncer.SchedulerConfig{
			Interval:      cfg.Sync.Interval.Duration(),
			Jitter:        cfg.Sync.Jitter.Duration(),
			MaxBackoff:    cfg.Sync.MaxBackoff.Duration(),
			DegradedAfter: cfg.Sync.DegradedAfter,
			Rescan:        cfg.Sync.Rescan.Duration(),
			FullResync:    cfg.Sync.FullResync.Duration(),
		},
		Log:      log,
		Metrics:  rec,
		Includes: includes,
		Listed:   checker.check,
	}, nil
}
