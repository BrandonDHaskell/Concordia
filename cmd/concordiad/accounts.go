package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/store"
)

// syncAccountsWithConfig enables the stored accounts config includes (those
// with an email and at least one calendar) and disables the rest, deleting
// their events, so an account removed from config or left without calendars
// stops syncing and nothing from it stays stored. Its rows and token file are
// left in place.
func syncAccountsWithConfig(ctx context.Context, cfg *config.Config, st *store.Store, log *slog.Logger) error {
	active := cfg.ActiveAccounts()
	refs := make([]string, 0, len(active))
	for _, a := range active {
		refs = append(refs, a.Ref())
	}
	disabled, err := st.SetAccountsEnabled(ctx, refs)
	if err != nil {
		return err
	}
	for _, ref := range disabled {
		log.Info("account not included in config, disabled and its stored events deleted", "credential_ref", ref)
	}
	// The person is otherwise only written at auth, so a rename in config
	// would never reach stored events.
	for _, a := range active {
		changed, err := st.SetAccountPerson(ctx, a.Ref(), a.Person)
		if errors.Is(err, store.ErrNotFound) {
			continue // not signed in yet; auth stores the person
		}
		if err != nil {
			return err
		}
		if changed {
			log.Info("account person changed in config, its calendars will fully resync",
				"account", a.Label(), "person", a.Person)
		}
	}
	for i, a := range cfg.Accounts {
		if !a.Active() {
			log.Warn("account has no email or no calendars, nothing is synced for it",
				"account_index", i, "person", a.Person, "provider", a.Provider)
		}
	}
	return nil
}

// applyIncludes deletes the stored data of every calendar config no longer
// lists, before anything syncs, so a calendar removed from an account's
// calendars is gone at the next start. Calendars newly listed are picked up by
// discovery, which sees the provider's listing.
func applyIncludes(ctx context.Context, cfg *config.Config, st *store.Store, log *slog.Logger) error {
	for _, acct := range cfg.ActiveAccounts() {
		row, err := st.AccountByCredentialRef(ctx, acct.Ref())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		purged, err := st.PurgeExcludedCalendars(ctx, row.ID, func(c model.Calendar) bool {
			return acct.IncludesCalendar(c.RemoteID, c.DisplayName)
		})
		if err != nil {
			return err
		}
		for _, c := range purged {
			log.Info("calendar not included in config, its stored events deleted",
				"calendar_id", c.RemoteID, "calendar", c.DisplayName, "account", acct.Label())
		}
	}
	return nil
}

// unmatchedEntries returns the entries of acct's calendars that match none of
// the listed calendars, in config order: usually a typo, which silently leaves
// that calendar out.
func unmatchedEntries(acct config.Account, listed []model.Calendar) []string {
	var out []string
	for _, name := range acct.Calendars {
		found := false
		for _, c := range listed {
			if name == c.RemoteID || name == c.DisplayName {
				found = true
				break
			}
		}
		if !found {
			out = append(out, name)
		}
	}
	return out
}

// listingChecker logs, once per process, each calendars entry that matches
// nothing the provider lists. Discovery calls it every rescan.
type listingChecker struct {
	byRef  map[string]config.Account
	log    *slog.Logger
	mu     sync.Mutex
	warned map[string]bool
}

func newListingChecker(cfg *config.Config, log *slog.Logger) *listingChecker {
	lc := &listingChecker{byRef: map[string]config.Account{}, log: log, warned: map[string]bool{}}
	for _, a := range cfg.ActiveAccounts() {
		lc.byRef[a.Ref()] = a
	}
	return lc
}

func (lc *listingChecker) check(acct model.Account, listed []model.Calendar) {
	a, ok := lc.byRef[acct.CredentialRef]
	if !ok {
		return
	}
	lc.mu.Lock()
	defer lc.mu.Unlock()
	for _, name := range unmatchedEntries(a, listed) {
		key := acct.CredentialRef + "\x00" + name
		if lc.warned[key] {
			continue
		}
		lc.warned[key] = true
		lc.log.Warn("calendars entry matches no calendar of the account; if the calendar was renamed, put its new name in calendars",
			"account", a.Label(), "entry", name)
	}
}

// findAccount returns the config account with the given email. providerKind,
// when set, narrows the match, since one address can be both a Google and a
// Microsoft login.
func findAccount(cfg *config.Config, providerKind, email string) (config.Account, error) {
	var found []config.Account
	for _, a := range cfg.Accounts {
		if a.MatchesEmail(email) && (providerKind == "" || a.Provider == providerKind) {
			found = append(found, a)
		}
	}
	switch len(found) {
	case 0:
		if providerKind != "" {
			return config.Account{}, fmt.Errorf("no %s account with email %q in config", providerKind, strings.TrimSpace(email))
		}
		return config.Account{}, fmt.Errorf("no account with email %q in config", strings.TrimSpace(email))
	case 1:
		return found[0], nil
	default:
		return config.Account{}, fmt.Errorf("email %q has more than one account in config; pass --provider", strings.TrimSpace(email))
	}
}
