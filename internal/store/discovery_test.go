package store

import (
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
)

func remoteIDs(cals []model.Calendar) []string {
	out := make([]string, len(cals))
	for i, c := range cals {
		out[i] = c.RemoteID
	}
	slices.Sort(out)
	return out
}

func TestReconcileCalendars(t *testing.T) {
	s, ctx := migratedStore(t)
	primary := calendarFixture(t, ctx, s)
	if _, err := s.UpsertCalendar(ctx, model.Calendar{AccountID: primary.AccountID, RemoteID: "old", DisplayName: "Old", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	ch, err := s.ReconcileCalendars(ctx, primary.AccountID, []model.Calendar{
		{RemoteID: "primary", DisplayName: "Primary (renamed)"},
		{RemoteID: "new", DisplayName: "Work", Redact: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteIDs(ch.Added); !slices.Equal(got, []string{"new"}) || !ch.Added[0].Redact || ch.Added[0].ID == 0 {
		t.Errorf("added = %+v, want new, redacted, with an id", ch.Added)
	}
	if got := remoteIDs(ch.Disabled); !slices.Equal(got, []string{"old"}) {
		t.Errorf("disabled = %v, want [old]", got)
	}

	byRemote := map[string]model.Calendar{}
	cals, _ := s.Calendars(ctx, primary.AccountID)
	for _, c := range cals {
		byRemote[c.RemoteID] = c
	}
	if c := byRemote["primary"]; c.DisplayName != "Primary (renamed)" || !c.Enabled {
		t.Errorf("primary = %+v, want renamed and enabled", c)
	}
	if c := byRemote["new"]; !c.Redact || !c.Enabled {
		t.Errorf("new = %+v, want redacted from the start", c)
	}

	// Listed again: re-enabled, with its rows intact.
	ch, err = s.ReconcileCalendars(ctx, primary.AccountID, []model.Calendar{
		{RemoteID: "primary", DisplayName: "Primary"}, {RemoteID: "new", DisplayName: "Work"}, {RemoteID: "old", DisplayName: "Old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteIDs(ch.Reenabled); !slices.Equal(got, []string{"old"}) || len(ch.Added) != 0 || len(ch.Disabled) != 0 {
		t.Errorf("changes = %+v, want only old re-enabled", ch)
	}
	// An existing calendar's redact flag belongs to SetCalendarRedact.
	cals, _ = s.Calendars(ctx, primary.AccountID)
	for _, c := range cals {
		if c.RemoteID == "new" && !c.Redact {
			t.Error("a listing without Redact cleared an existing calendar's flag")
		}
	}

	// An empty listing (a provider glitch) disables nothing.
	ch, err = s.ReconcileCalendars(ctx, primary.AccountID, nil)
	if err != nil || len(ch.Disabled) != 0 {
		t.Errorf("empty listing: %+v, %v; want no changes", ch, err)
	}
}

func TestSetAccountsEnabled(t *testing.T) {
	s, ctx := migratedStore(t)
	for _, ref := range []string{"a", "b"} {
		if _, err := s.UpsertAccount(ctx, model.Account{Person: "p", Provider: model.ProviderGoogle, DisplayName: ref, CredentialRef: ref, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}

	disabled, err := s.SetAccountsEnabled(ctx, []string{"a"})
	if err != nil || !slices.Equal(disabled, []string{"b"}) {
		t.Fatalf("SetAccountsEnabled([a]) = %v, %v; want [b]", disabled, err)
	}
	accts, _ := s.EnabledAccounts(ctx)
	if len(accts) != 1 {
		t.Errorf("enabled accounts = %d, want 1", len(accts))
	}

	// Back in config: enabled again.
	disabled, err = s.SetAccountsEnabled(ctx, []string{"a", "b"})
	if err != nil || len(disabled) != 0 {
		t.Fatalf("SetAccountsEnabled([a b]) = %v, %v; want none disabled", disabled, err)
	}
	if accts, _ := s.EnabledAccounts(ctx); len(accts) != 2 {
		t.Errorf("enabled accounts = %d, want 2", len(accts))
	}
}

func TestOccurrencesHideDisabledCalendarsAndAccounts(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)
	start := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		id, err := s.UpsertEvent(ctx, tx, model.Event{CalendarID: cal.ID, RemoteID: "e", UID: "e", Start: start, End: start.Add(time.Hour), TZID: "UTC"})
		if err != nil {
			return err
		}
		return s.ReplaceOccurrences(ctx, tx, id, []model.Occurrence{{EventID: id, Owner: "brandon", Summary: "Visible", Start: start, End: start.Add(time.Hour)}})
	})

	count := func() int {
		t.Helper()
		rows, err := s.Occurrences(ctx, OccurrenceQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if n := count(); n != 1 {
		t.Fatalf("baseline = %d, want 1", n)
	}

	if _, err := s.ReconcileCalendars(ctx, cal.AccountID, []model.Calendar{{RemoteID: "other", DisplayName: "Other"}}); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Errorf("disabled calendar still served: %d rows", n)
	}
	if _, err := s.ReconcileCalendars(ctx, cal.AccountID, []model.Calendar{{RemoteID: "primary", DisplayName: "Primary"}}); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 1 {
		t.Errorf("re-enabled calendar not served: %d rows", n)
	}

	if _, err := s.SetAccountsEnabled(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Errorf("disabled account still served: %d rows", n)
	}
}

func TestCalendarRedactInTx(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)
	if _, err := s.SetCalendarRedact(ctx, cal.ID, true); err != nil {
		t.Fatal(err)
	}
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		got, err := s.CalendarRedact(ctx, tx, cal.ID)
		if err != nil || !got {
			t.Errorf("CalendarRedact = %v, %v; want true", got, err)
		}
		return nil
	})
}

// Disabling, re-enabling or renaming a calendar, or changing which accounts
// are enabled, changes what is served, so it bumps change_seq for open web
// views and the CalDAV cache. A no-op reconcile does not.
func TestEnablementChangesBumpChangeSeq(t *testing.T) {
	s, ctx := migratedStore(t)
	primary := calendarFixture(t, ctx, s) // account "gmail", calendar "primary" named "Primary"
	acct := primary.AccountID

	seq := func() int64 {
		t.Helper()
		v, err := s.ChangeSeq(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	steps := []struct {
		name string
		do   func() error
		want int64
	}{
		{"unchanged listing", func() error {
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "primary", DisplayName: "Primary"}})
			return err
		}, 0},
		{"rename", func() error {
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "primary", DisplayName: "Home"}})
			return err
		}, 1},
		{"disable primary, add other", func() error {
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "other", DisplayName: "Other"}})
			return err
		}, 2},
		{"repeat", func() error {
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "other", DisplayName: "Other"}})
			return err
		}, 2},
		{"accounts unchanged", func() error { _, err := s.SetAccountsEnabled(ctx, []string{"gmail"}); return err }, 2},
		{"account removed", func() error { _, err := s.SetAccountsEnabled(ctx, nil); return err }, 3},
	}
	for _, st := range steps {
		if err := st.do(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
		if got := seq(); got != st.want {
			t.Errorf("after %s: change_seq = %d, want %d", st.name, got, st.want)
		}
	}
}
