package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/store"
)

// redactionPolicy lists, per account credential ref, the calendars (by
// display name or remote id) whose events are reduced to busy blocks at
// normalize: summary, location, and the raw payload never reach the database
// (invariant 8). Config does not set one today, so nothing is redacted; the
// machinery stays for a future way to choose calendars.
type redactionPolicy map[string][]string

// redacts reports whether policy redacts a calendar of the account with ref.
func (p redactionPolicy) redacts(ref, remoteID, displayName string) bool {
	for _, name := range p[ref] {
		if name == remoteID || name == displayName {
			return true
		}
	}
	return false
}

// applyRedaction makes every stored calendar's redact flag match policy. Run
// before anything syncs, a calendar newly listed there is scrubbed before
// another event of it is written.
//
// An account that has not been authorized yet has no stored calendars and is
// skipped. A policy entry that matches none of an authorized account's
// calendars is logged as an error, since a typo there means that calendar's
// detail is still being stored.
func applyRedaction(ctx context.Context, accounts []config.Account, policy redactionPolicy, st *store.Store, log *slog.Logger) error {
	for _, acct := range accounts {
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

		entries := policy[acct.Ref()]
		matched := make(map[string]bool, len(entries))
		for _, cal := range cals {
			want := false
			for _, name := range entries {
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
					"account", acct.Label(), "redact", want)
			}
		}
		for _, name := range entries {
			if !matched[name] {
				log.Error("redaction entry matches no calendar of the account",
					"account", acct.Label(), "entry", name)
			}
		}
	}
	return nil
}
