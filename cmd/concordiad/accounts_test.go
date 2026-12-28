package main

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/store"
)

// seedAccount stores an account for acct with one calendar per name, each
// holding one event, and returns the calendars by name.
func seedAccount(t *testing.T, ctx context.Context, st *store.Store, acct config.Account, names ...string) map[string]model.Calendar {
	t.Helper()
	row, err := st.UpsertAccount(ctx, model.Account{
		Person: acct.Person, Provider: acct.Provider, DisplayName: acct.Label(),
		CredentialRef: acct.Ref(), Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]model.Calendar{}
	start := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)
	for _, n := range names {
		cal, err := st.UpsertCalendar(ctx, model.Calendar{AccountID: row.ID, RemoteID: "id-" + n, DisplayName: n, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := st.UpsertEvent(ctx, tx, model.Event{
				CalendarID: cal.ID, RemoteID: "e-" + n, UID: "e-" + n, Summary: n + " event",
				Start: start, End: start.Add(time.Hour), TZID: "UTC",
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		out[n] = cal
	}
	return out
}

func eventCount(t *testing.T, ctx context.Context, st *store.Store, calID int64) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM events WHERE calendar_id = ?`, calID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func openTestStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/c.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return st, ctx
}

func TestStartupDeletesWhatConfigNoLongerIncludes(t *testing.T) {
	st, ctx := openTestStore(t)
	alex := config.Account{Person: "alex", Provider: model.ProviderGoogle, Email: "alex@example.com", Calendars: []string{"Family"}}
	sam := config.Account{Person: "sam", Provider: model.ProviderGoogle, Email: "sam@example.com"} // no calendars
	alexCals := seedAccount(t, ctx, st, alex, "Family", "Work")
	samCals := seedAccount(t, ctx, st, sam, "Family")
	cfg := &config.Config{Accounts: []config.Account{alex, sam}}

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if err := syncAccountsWithConfig(ctx, cfg, st, log); err != nil {
		t.Fatal(err)
	}
	if err := applyIncludes(ctx, cfg, st, log); err != nil {
		t.Fatal(err)
	}

	if n := eventCount(t, ctx, st, alexCals["Family"].ID); n != 1 {
		t.Errorf("included calendar lost its events: %d", n)
	}
	if n := eventCount(t, ctx, st, alexCals["Work"].ID); n != 0 {
		t.Errorf("calendar left out of calendars still holds %d events", n)
	}
	if n := eventCount(t, ctx, st, samCals["Family"].ID); n != 0 {
		t.Errorf("account with no calendars still holds %d events", n)
	}
	enabled, err := st.EnabledCalendars(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(enabled) != 1 || enabled[0].ID != alexCals["Family"].ID {
		t.Errorf("sync worklist = %+v, want only alex's Family", enabled)
	}
	if !strings.Contains(logs.String(), "nothing is synced for it") {
		t.Errorf("no warning for the account with no calendars:\n%s", logs.String())
	}
}

func TestUnmatchedEntries(t *testing.T) {
	acct := config.Account{Email: "a@example.com", Calendars: []string{"Family", "id-2", "Famly"}}
	listed := []model.Calendar{{RemoteID: "id-1", DisplayName: "Family"}, {RemoteID: "id-2", DisplayName: "Holiday"}}
	if got := unmatchedEntries(acct, listed); !slices.Equal(got, []string{"Famly"}) {
		t.Errorf("unmatched = %v, want [Famly]", got)
	}
}

func TestListingCheckerWarnsOnce(t *testing.T) {
	acct := config.Account{Person: "a", Provider: model.ProviderGoogle, Email: "a@example.com", Calendars: []string{"Famly"}}
	var logs bytes.Buffer
	lc := newListingChecker(&config.Config{Accounts: []config.Account{acct}}, slog.New(slog.NewTextHandler(&logs, nil)))
	stored := model.Account{CredentialRef: acct.Ref()}
	listed := []model.Calendar{{RemoteID: "id-1", DisplayName: "Family"}}
	lc.check(stored, listed)
	lc.check(stored, listed)
	if n := strings.Count(logs.String(), "matches no calendar"); n != 1 {
		t.Errorf("warned %d times, want once:\n%s", n, logs.String())
	}
}

// A person renamed in config reaches the stored account at the next start and
// forces a full resync, so stored occurrences pick up the new name.
func TestStartupAppliesRenamedPerson(t *testing.T) {
	st, ctx := openTestStore(t)
	acct := config.Account{Person: "alex", Provider: model.ProviderGoogle, Email: "alex@example.com", Calendars: []string{"Family"}}
	cal := seedAccount(t, ctx, st, acct, "Family")["Family"]
	if err := st.WithTx(ctx, func(tx *sql.Tx) error {
		return st.SetSyncToken(ctx, tx, cal.ID, "tok", time.Now())
	}); err != nil {
		t.Fatal(err)
	}

	acct.Person = "Alex"
	var logs bytes.Buffer
	cfg := &config.Config{Accounts: []config.Account{acct}}
	if err := syncAccountsWithConfig(ctx, cfg, st, slog.New(slog.NewTextHandler(&logs, nil))); err != nil {
		t.Fatal(err)
	}

	row, err := st.AccountByCredentialRef(ctx, acct.Ref())
	if err != nil || row.Person != "Alex" {
		t.Fatalf("stored person = %q (err %v), want Alex", row.Person, err)
	}
	if c, _ := st.CalendarByID(ctx, cal.ID); c.SyncToken != "" {
		t.Error("sync token kept; stored occurrences would keep the old name")
	}
	if !strings.Contains(logs.String(), "person changed") {
		t.Errorf("no log line for the rename:\n%s", logs.String())
	}
}
