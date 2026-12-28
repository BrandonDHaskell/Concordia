package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"time"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/normalize"
	"github.com/bhaskell/Concordia/internal/store"
	"github.com/bhaskell/Concordia/internal/syncer"
)

func runSyncOnce(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flag.NewFlagSet("sync-once", flag.ExitOnError)
	configPath := fs.String("config", "config.toml", "path to the TOML config file")
	account := fs.String("account", "", "email of the config account to sync")
	providerKind := fs.String("provider", "", "provider of the account, when its email has more than one")
	calendarID := fs.String("calendar", "", "restrict to one calendar by remote id")
	full := fs.Bool("full", false, "ignore stored sync tokens and re-fetch the whole window")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *account == "" {
		return fmt.Errorf("--account is required")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	acct, err := findAccount(cfg, *providerKind, *account)
	if err != nil {
		return err
	}
	if !acct.Active() {
		return fmt.Errorf("account %q lists no calendars in config, so nothing is synced for it", acct.Label())
	}

	tokStore, err := authFileTokenStore(cfg)
	if err != nil {
		return err
	}

	st, err := store.Open(ctx, cfg.Server.Database)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		return err
	}

	if err := syncAccountsWithConfig(ctx, cfg, st, log); err != nil {
		return err
	}
	row, err := st.AccountByCredentialRef(ctx, acct.Ref())
	if err != nil {
		return fmt.Errorf("account not authorized yet (run: concordiad auth %s --account %s): %w", acct.Provider, acct.Label(), err)
	}

	prov, err := buildProvider(ctx, cfg, acct, tokStore)
	if err != nil {
		return err
	}
	// Bring the stored calendars in line with config and the provider's
	// listing first, so a newly listed calendar syncs now and an unlisted
	// one is purged rather than synced.
	listed, err := prov.Calendars(ctx)
	if err != nil {
		return fmt.Errorf("listing calendars: %w", err)
	}
	for i := range listed {
		listed[i].AccountID = row.ID
	}
	if _, err := st.ReconcileCalendars(ctx, row.ID, listed, func(c model.Calendar) bool {
		return acct.IncludesCalendar(c.RemoteID, c.DisplayName)
	}); err != nil {
		return err
	}
	for _, name := range unmatchedEntries(acct, listed) {
		log.Warn("calendars entry matches no calendar of the account", "account", acct.Label(), "entry", name)
	}
	calendars, err := st.Calendars(ctx, row.ID)
	if err != nil {
		return err
	}

	engine, err := rulesEngine(cfg)
	if err != nil {
		return err
	}

	sy := &syncer.Syncer{
		Store:  st,
		Window: model.NewWindow(time.Now(), cfg.Server.WindowBack.Duration(), cfg.Server.WindowFwd.Duration()),
		Rules:  engine,
		Log:    log,
	}

	var synced, failed int
	for _, cal := range calendars {
		if !cal.Enabled || (*calendarID != "" && cal.RemoteID != *calendarID) {
			continue
		}
		if *full {
			cal.SyncToken = ""
		}
		res, err := sy.Calendar(ctx, prov, normalize.Event, cal, acct.Provider, row.Person)
		if err != nil {
			failed++
			msg := syncer.ScrubError(err)
			log.Error("calendar sync failed", "calendar", cal.RemoteID, "err", msg)
			if serr := st.SetCalendarError(ctx, cal.ID, msg); serr != nil {
				log.Error("recording calendar error", "calendar", cal.RemoteID, "err", serr)
			}
			continue
		}
		synced++
		log.Info("calendar synced",
			"calendar", cal.RemoteID,
			"changed", res.Changed, "deleted", res.Deleted,
			"occurrences", res.Occurrences, "full_resync", res.FullResync)
	}

	log.Info("sync-once complete", "account", acct.Label(), "synced", synced, "failed", failed)
	if failed > 0 {
		return fmt.Errorf("%d calendar(s) failed to sync", failed)
	}
	return nil
}
