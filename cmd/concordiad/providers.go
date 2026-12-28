package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"golang.org/x/oauth2"

	"github.com/bhaskell/Concordia/internal/auth"
	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
	caldavprov "github.com/bhaskell/Concordia/internal/provider/caldav"
	googleprov "github.com/bhaskell/Concordia/internal/provider/google"
	graphprov "github.com/bhaskell/Concordia/internal/provider/graph"
)

// calendarProvider is a provider that can also enumerate its calendars.
type calendarProvider interface {
	provider.Provider
	provider.CalendarLister
}

// tokenDir is where per-account OAuth token files live: under the systemd state
// directory in production, alongside the database in a dev checkout.
func tokenDir(cfg *config.Config) string {
	if d := os.Getenv("STATE_DIRECTORY"); d != "" {
		return filepath.Join(d, "tokens")
	}
	return filepath.Join(filepath.Dir(cfg.Server.Database), "tokens")
}

func authFileTokenStore(cfg *config.Config) (*auth.FileTokenStore, error) {
	return auth.NewFileTokenStore(tokenDir(cfg))
}

// oauthConfigFor returns the OAuth config for an account's provider.
func oauthConfigFor(cfg *config.Config, acct config.Account) (*oauth2.Config, error) {
	return oauthConfigForKind(cfg, acct.Provider)
}

func oauthConfigForKind(cfg *config.Config, providerKind string) (*oauth2.Config, error) {
	switch providerKind {
	case model.ProviderGoogle:
		return loadGoogleOAuthConfig(cfg)
	case model.ProviderGraph:
		if cfg.Graph.ClientID == "" {
			return nil, fmt.Errorf("[ms-graph] client_id is not set")
		}
		return auth.GraphConfig(cfg.Graph.ClientID, cfg.Graph.Tenant), nil
	default:
		return nil, fmt.Errorf("provider %q does not use OAuth", providerKind)
	}
}

// buildProvider constructs the calendar provider for a config account from its
// stored token.
func buildProvider(ctx context.Context, cfg *config.Config, acct config.Account, tokStore *auth.FileTokenStore) (calendarProvider, error) {
	return buildProviderFor(ctx, cfg, tokStore, acct.Provider, acct.Ref())
}

// buildProviderFor constructs a provider from a provider kind and credential
// ref, so the scheduler can build one from a stored model.Account.
func buildProviderFor(ctx context.Context, cfg *config.Config, tokStore *auth.FileTokenStore, providerKind, credRef string) (calendarProvider, error) {
	if providerKind == model.ProviderICloud {
		pw, err := tokStore.LoadPassword(credRef)
		if err != nil {
			return nil, err
		}
		return icloudProvider(cfg, pw)
	}
	oauthCfg, err := oauthConfigForKind(cfg, providerKind)
	if err != nil {
		return nil, err
	}
	ts, err := auth.TokenSource(ctx, oauthCfg, tokStore, credRef)
	if err != nil {
		return nil, err
	}
	return providerFromClient(ctx, cfg, providerKind, oauth2.NewClient(ctx, ts))
}

// icloudProvider builds the CalDAV provider for an iCloud account. The
// password lives only in the provider's transport from here on.
func icloudProvider(cfg *config.Config, pw auth.AppPassword) (identifiedProvider, error) {
	return caldavprov.New(cfg.ICloud.EndpointOrDefault(), pw.Username, pw.Password,
		cfg.Server.WindowBack.Duration(), cfg.Server.WindowFwd.Duration())
}

// identifiedProvider is a provider that can list its calendars and report the
// signed-in account's email.
type identifiedProvider interface {
	calendarProvider
	provider.AccountIdentifier
}

// providerFromClient constructs a provider on an already-authenticated client.
func providerFromClient(ctx context.Context, cfg *config.Config, providerKind string, client *http.Client) (identifiedProvider, error) {
	wb, wf := cfg.Server.WindowBack.Duration(), cfg.Server.WindowFwd.Duration()
	switch providerKind {
	case model.ProviderGoogle:
		return googleprov.New(ctx, client, wb, wf)
	case model.ProviderGraph:
		return graphprov.New(client, wb, wf), nil
	default:
		return nil, fmt.Errorf("no provider implementation for %q", providerKind)
	}
}
