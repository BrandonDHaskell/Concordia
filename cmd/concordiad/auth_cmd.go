package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/bhaskell/Concordia/internal/auth"
	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/store"
)

// authFlowTimeout bounds how long we wait for the user to complete the browser
// authorization.
const authFlowTimeout = 5 * time.Minute

// authOut is where the auth commands talk to the person running them.
var authOut io.Writer = os.Stderr

func runAuth(ctx context.Context, args []string, log *slog.Logger) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: concordiad auth <%s|%s|%s> --account <email> [--open]", model.ProviderGoogle, model.ProviderGraph, model.ProviderICloud)
	}
	providerKind := args[0]
	switch providerKind {
	case model.ProviderGoogle, model.ProviderGraph, model.ProviderICloud:
	default:
		return fmt.Errorf("unknown auth provider %q (want %s, %s, or %s)", providerKind, model.ProviderGoogle, model.ProviderGraph, model.ProviderICloud)
	}

	fs := flag.NewFlagSet("auth "+providerKind, flag.ExitOnError)
	configPath := fs.String("config", "config.toml", "path to the TOML config file")
	account := fs.String("account", "", "email of the config account to authorize")
	open := fs.Bool("open", false, "open the authorization URL in a browser (google and ms-graph)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *account == "" {
		return fmt.Errorf("--account is required")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	acct, err := findAccount(cfg, providerKind, *account)
	if err != nil {
		return err
	}
	if providerKind == model.ProviderICloud {
		return authICloud(ctx, cfg, acct, readPasswordFromTerminal, log)
	}

	oauthCfg, err := oauthConfigFor(cfg, acct)
	if err != nil {
		return err
	}
	tokStore, err := authFileTokenStore(cfg)
	if err != nil {
		return err
	}

	flowCtx, cancel := context.WithTimeout(ctx, authFlowTimeout)
	defer cancel()
	tok, err := auth.Authorize(flowCtx, oauthCfg, auth.AuthorizeOptions{
		Prompt:      os.Stderr,
		OpenBrowser: *open,
	})
	if err != nil {
		return err
	}

	// Check who signed in before keeping the token: a browser signed in to
	// the wrong account would otherwise file that account's calendars under
	// this person.
	prov, err := providerFromClient(ctx, cfg, providerKind, oauthCfg.Client(ctx, tok))
	if err != nil {
		return err
	}
	signedIn, err := prov.AccountEmail(ctx)
	if err != nil {
		return fmt.Errorf("reading the signed-in account's email: %w", err)
	}
	if !acct.MatchesEmail(signedIn) {
		return fmt.Errorf("signed in as %q, but this config account is %q; sign in with %q (the token was not saved)",
			signedIn, acct.Label(), acct.Label())
	}
	cals, err := prov.Calendars(ctx)
	if err != nil {
		return fmt.Errorf("listing calendars: %w", err)
	}
	if err := tokStore.Save(acct.Ref(), tok); err != nil {
		return err
	}
	return recordAuthorized(ctx, cfg, acct, cals, log)
}

// recordAuthorized registers a newly authorized account and its included
// calendars in the store, then prints which calendars config includes.
func recordAuthorized(ctx context.Context, cfg *config.Config, acct config.Account, cals []model.Calendar, log *slog.Logger) error {

	included := 0
	if acct.Active() {
		st, err := store.Open(ctx, cfg.Server.Database)
		if err != nil {
			return err
		}
		defer st.Close()
		if err := st.Migrate(ctx); err != nil {
			return err
		}
		row, err := st.UpsertAccount(ctx, model.Account{
			Person:        acct.Person,
			Provider:      acct.Provider,
			DisplayName:   acct.Label(),
			CredentialRef: acct.Ref(),
			Enabled:       true,
		})
		if err != nil {
			return err
		}
		for i := range cals {
			cals[i].AccountID = row.ID
		}
		if _, err := st.ReconcileCalendars(ctx, row.ID, cals, func(c model.Calendar) bool {
			return acct.IncludesCalendar(c.RemoteID, c.DisplayName)
		}); err != nil {
			return err
		}
	}

	fmt.Fprintf(authOut, "\nAuthorized %s (%s). %d calendars:\n", acct.Label(), acct.Provider, len(cals))
	for _, c := range cals {
		mark := "not included"
		if acct.IncludesCalendar(c.RemoteID, c.DisplayName) {
			mark = "included"
			included++
		}
		fmt.Fprintf(authOut, "  %-12s %-30s %s\n", mark, c.DisplayName, c.RemoteID)
	}
	for _, name := range unmatchedEntries(acct, cals) {
		fmt.Fprintf(authOut, "  warning: calendars entry %q matches none of these\n", name)
	}
	if !acct.Active() {
		fmt.Fprintf(authOut, "\nNothing is synced until this account lists calendars in config, by name or id.\n")
	}
	log.Info("account authorized",
		"account", acct.Label(), "provider", acct.Provider,
		"calendars", len(cals), "included", included)
	return nil
}
