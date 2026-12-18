package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/store"
)

// applyRedaction makes every stored calendar's redact flag match the config's
// redact_calendars. It runs before anything syncs, so a calendar newly listed
// there is scrubbed before another event of it is written, and a config edit
// takes effect at the next start without re-running "concordiad auth".
//
// An account that has not been authorized yet has no stored calendars and is
// skipped. A redact_calendars entry that matches none of an authorized
// account's calendars is logged as an error, since a typo there means that
// calendar's detail is still being stored.
func applyRedaction(ctx context.Context, cfg *config.Config, st *store.Store, log *slog.Logger) error {
	for _, acct := range cfg.Accounts {
		row, err := st.AccountByCredentialRef(ctx, acct.Ref())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		cals, err := st.Calendars(ctx, row.ID)
		if err != nil {
			return err
		}

		matched := make(map[string]bool, len(acct.RedactCalendars))
		for _, cal := range cals {
			want := false
			for _, name := range acct.RedactCalendars {
				if name == cal.RemoteID || name == cal.DisplayName {
					want = true
					matched[name] = true
				}
			}
			changed, err := st.SetCalendarRedact(ctx, cal.ID, want)
			if err != nil {
				return err
			}
			if changed {
				log.Info("calendar redaction changed",
					"calendar_id", cal.RemoteID, "calendar", cal.DisplayName,
					"account", acct.Name, "redact", want)
			}
		}
		for _, name := range acct.RedactCalendars {
			if !matched[name] {
				log.Error("redact_calendars entry matches no calendar of the account",
					"account", acct.Name, "entry", name)
			}
		}
	}
	return nil
}
