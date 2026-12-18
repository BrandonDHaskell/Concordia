package main

import (
	"context"
	"log/slog"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/store"
)

// syncAccountsWithConfig disables stored accounts that are no longer in config,
// and re-enables ones that are back, so a removed account stops syncing and
// its events stop being served. Its rows and token file are left in place.
func syncAccountsWithConfig(ctx context.Context, cfg *config.Config, st *store.Store, log *slog.Logger) error {
	refs := make([]string, 0, len(cfg.Accounts))
	for _, a := range cfg.Accounts {
		refs = append(refs, a.Ref())
	}
	disabled, err := st.SetAccountsEnabled(ctx, refs)
	if err != nil {
		return err
	}
	for _, ref := range disabled {
		log.Info("account no longer in config, disabled", "credential_ref", ref)
	}
	return nil
}
