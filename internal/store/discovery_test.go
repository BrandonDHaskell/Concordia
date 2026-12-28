package store

import (
	"context"
	"database/sql"
	"errors"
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
		{RemoteID: "new", DisplayName: "Work"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteIDs(ch.Added); !slices.Equal(got, []string{"new"}) || ch.Added[0].ID == 0 {
		t.Errorf("added = %+v, want new with an id", ch.Added)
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

	// Listed again: re-enabled, with its rows intact.
	ch, err = s.ReconcileCalendars(ctx, primary.AccountID, []model.Calendar{
		{RemoteID: "primary", DisplayName: "Primary"}, {RemoteID: "new", DisplayName: "Work"}, {RemoteID: "old", DisplayName: "Old"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteIDs(ch.Reenabled); !slices.Equal(got, []string{"old"}) || len(ch.Added) != 0 || len(ch.Disabled) != 0 {
		t.Errorf("changes = %+v, want only old re-enabled", ch)
	}

	// An empty listing (a provider glitch) disables nothing.
	ch, err = s.ReconcileCalendars(ctx, primary.AccountID, nil, nil)
	if err != nil || len(ch.Disabled) != 0 {
		t.Errorf("empty listing: %+v, %v; want no changes", ch, err)
	}
}

// storeEvent writes one event with an occurrence to cal and returns nothing;
// eventCount reports how many events a calendar holds.
func storeEvent(t *testing.T, ctx context.Context, s *Store, cal model.Calendar, rid string) {
	t.Helper()
	start := time.Date(2026, 9, 14, 9, 0, 0, 0, time.UTC)
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		id, err := s.UpsertEvent(ctx, tx, model.Event{
			CalendarID: cal.ID, RemoteID: rid, UID: rid, Summary: "Private " + rid,
			Start: start, End: start.Add(time.Hour), TZID: "UTC",
		})
		if err != nil {
			return err
		}
		return s.ReplaceOccurrences(ctx, tx, id, []model.Occurrence{{EventID: id, Owner: "alex", Summary: "Private " + rid, Start: start, End: start.Add(time.Hour)}})
	})
	setSyncToken(t, ctx, s, cal.ID, "tok", time.Now())
}

func rowCounts(t *testing.T, ctx context.Context, s *Store, calID int64) (events, occs int) {
	t.Helper()
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE calendar_id = ?`, calID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FROM occurrences WHERE event_id IN (SELECT id FROM events WHERE calendar_id = ?)`, calID).Scan(&occs); err != nil {
		t.Fatal(err)
	}
	var all int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM occurrences o LEFT JOIN events e ON e.id = o.event_id WHERE e.id IS NULL`).Scan(&all); err != nil || all != 0 {
		t.Fatalf("orphan occurrences = %d, %v", all, err)
	}
	return events, occs
}

func TestReconcileCalendarsExcludesAndPurges(t *testing.T) {
	s, ctx := migratedStore(t)
	primary := calendarFixture(t, ctx, s) // "primary", named "Primary"
	storeEvent(t, ctx, s, primary, "e1")
	only := func(names ...string) func(model.Calendar) bool {
		return func(c model.Calendar) bool { return slices.Contains(names, c.DisplayName) }
	}
	listing := []model.Calendar{{RemoteID: "primary", DisplayName: "Primary"}, {RemoteID: "fam", DisplayName: "Family"}}

	// Family is included and new; Primary is no longer included.
	ch, err := s.ReconcileCalendars(ctx, primary.AccountID, listing, only("Family"))
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteIDs(ch.Added); !slices.Equal(got, []string{"fam"}) {
		t.Errorf("added = %v, want [fam]", got)
	}
	if got := remoteIDs(ch.Excluded); !slices.Equal(got, []string{"primary"}) {
		t.Errorf("excluded = %v, want [primary]", got)
	}
	if ev, occ := rowCounts(t, ctx, s, primary.ID); ev != 0 || occ != 0 {
		t.Errorf("excluded calendar still holds %d events, %d occurrences", ev, occ)
	}
	c, err := s.CalendarByID(ctx, primary.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.Enabled || c.SyncToken != "" || !c.LastSyncAt.IsZero() {
		t.Errorf("excluded calendar = %+v, want disabled with no sync state", c)
	}
	if cals, _ := s.EnabledCalendars(ctx); len(cals) != 1 || cals[0].RemoteID != "fam" {
		t.Errorf("sync worklist = %v, want only fam", remoteIDs(cals))
	}

	// Repeated: nothing more to do.
	ch, err = s.ReconcileCalendars(ctx, primary.AccountID, listing, only("Family"))
	if err != nil || len(ch.Excluded) != 0 || len(ch.Added) != 0 {
		t.Errorf("repeat = %+v, %v; want no changes", ch, err)
	}

	// Included again: re-enabled with no token, so its next sync is full.
	ch, err = s.ReconcileCalendars(ctx, primary.AccountID, listing, only("Family", "Primary"))
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteIDs(ch.Reenabled); !slices.Equal(got, []string{"primary"}) {
		t.Errorf("reenabled = %v, want [primary]", got)
	}
	if c, _ := s.CalendarByID(ctx, primary.ID); !c.Enabled || c.SyncToken != "" {
		t.Errorf("re-included calendar = %+v, want enabled with no token", c)
	}
}

func TestReconcileCalendarsNeverStoresUnincluded(t *testing.T) {
	s, ctx := migratedStore(t)
	primary := calendarFixture(t, ctx, s)
	ch, err := s.ReconcileCalendars(ctx, primary.AccountID, []model.Calendar{
		{RemoteID: "primary", DisplayName: "Primary"}, {RemoteID: "later", DisplayName: "Created later"},
	}, func(c model.Calendar) bool { return c.RemoteID == "primary" })
	if err != nil || len(ch.Added) != 0 {
		t.Fatalf("changes = %+v, %v; want nothing added", ch, err)
	}
	cals, _ := s.Calendars(ctx, primary.AccountID)
	if got := remoteIDs(cals); !slices.Equal(got, []string{"primary"}) {
		t.Errorf("stored calendars = %v, want only primary", got)
	}
}

func TestPurgeExcludedCalendars(t *testing.T) {
	s, ctx := migratedStore(t)
	primary := calendarFixture(t, ctx, s)
	storeEvent(t, ctx, s, primary, "e1")
	before, _ := s.ChangeSeq(ctx)

	purged, err := s.PurgeExcludedCalendars(ctx, primary.AccountID, func(model.Calendar) bool { return false })
	if err != nil || len(purged) != 1 {
		t.Fatalf("purged = %v, %v; want primary", remoteIDs(purged), err)
	}
	if ev, occ := rowCounts(t, ctx, s, primary.ID); ev != 0 || occ != 0 {
		t.Errorf("after purge: %d events, %d occurrences", ev, occ)
	}
	if after, _ := s.ChangeSeq(ctx); after != before+1 {
		t.Errorf("change_seq %d -> %d, want one bump", before, after)
	}
	// Nothing left to purge: no change, no bump.
	if purged, err := s.PurgeExcludedCalendars(ctx, primary.AccountID, func(model.Calendar) bool { return false }); err != nil || len(purged) != 0 {
		t.Errorf("second purge = %v, %v", remoteIDs(purged), err)
	}
	// Included calendars are untouched, and none is re-enabled here.
	if c, _ := s.CalendarByID(ctx, primary.ID); c.Enabled {
		t.Error("PurgeExcludedCalendars re-enabled a calendar")
	}
}

func TestSetAccountsEnabledPurgesDisabledAccounts(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s) // account "gmail"
	storeEvent(t, ctx, s, cal, "e1")

	if _, err := s.SetAccountsEnabled(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if ev, occ := rowCounts(t, ctx, s, cal.ID); ev != 0 || occ != 0 {
		t.Errorf("disabled account still holds %d events, %d occurrences", ev, occ)
	}
	if c, _ := s.CalendarByID(ctx, cal.ID); c.SyncToken != "" {
		t.Error("disabled account kept its sync token; re-adding it would miss events")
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
		return s.ReplaceOccurrences(ctx, tx, id, []model.Occurrence{{EventID: id, Owner: "alex", Summary: "Visible", Start: start, End: start.Add(time.Hour)}})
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

	if _, err := s.ReconcileCalendars(ctx, cal.AccountID, []model.Calendar{{RemoteID: "other", DisplayName: "Other"}}, nil); err != nil {
		t.Fatal(err)
	}
	if n := count(); n != 0 {
		t.Errorf("disabled calendar still served: %d rows", n)
	}
	if _, err := s.ReconcileCalendars(ctx, cal.AccountID, []model.Calendar{{RemoteID: "primary", DisplayName: "Primary"}}, nil); err != nil {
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

func TestCalendarSyncableInTx(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)
	check := func(want bool) {
		t.Helper()
		inTx(t, ctx, s, func(tx *sql.Tx) error {
			got, err := s.CalendarSyncable(ctx, tx, cal.ID)
			if err != nil || got != want {
				t.Errorf("CalendarSyncable = %v, %v; want %v", got, err, want)
			}
			return nil
		})
	}
	check(true)
	if _, err := s.PurgeExcludedCalendars(ctx, cal.AccountID, func(model.Calendar) bool { return false }); err != nil {
		t.Fatal(err)
	}
	check(false)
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
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "primary", DisplayName: "Primary"}}, nil)
			return err
		}, 0},
		{"rename", func() error {
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "primary", DisplayName: "Home"}}, nil)
			return err
		}, 1},
		{"disable primary, add other", func() error {
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "other", DisplayName: "Other"}}, nil)
			return err
		}, 2},
		{"repeat", func() error {
			_, err := s.ReconcileCalendars(ctx, acct, []model.Calendar{{RemoteID: "other", DisplayName: "Other"}}, nil)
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

func TestSetAccountPersonClearsTokensOnChange(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s) // account "gmail", person "alex"
	setToken := func() {
		inTx(t, ctx, s, func(tx *sql.Tx) error {
			return s.SetSyncToken(ctx, tx, cal.ID, "tok", time.Now())
		})
	}
	setToken()

	changed, err := s.SetAccountPerson(ctx, "gmail", "alex")
	if err != nil || changed {
		t.Fatalf("same person: changed=%v err=%v, want false, nil", changed, err)
	}
	if c, _ := s.CalendarByID(ctx, cal.ID); c.SyncToken != "tok" {
		t.Error("unchanged person cleared the sync token")
	}

	changed, err = s.SetAccountPerson(ctx, "gmail", "Alex")
	if err != nil || !changed {
		t.Fatalf("renamed person: changed=%v err=%v, want true, nil", changed, err)
	}
	if a, _ := s.AccountByCredentialRef(ctx, "gmail"); a.Person != "Alex" {
		t.Errorf("person = %q, want Alex", a.Person)
	}
	if c, _ := s.CalendarByID(ctx, cal.ID); c.SyncToken != "" {
		t.Error("renamed person kept the sync token; old occurrences would keep the old name")
	}

	if _, err := s.SetAccountPerson(ctx, "missing", "x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown ref: err = %v, want ErrNotFound", err)
	}
}

func TestServedCalendars(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s) // "Primary" in account "Gmail"
	_, _ = s.UpsertCalendar(ctx, model.Calendar{AccountID: cal.AccountID, RemoteID: "off", DisplayName: "Off", Enabled: false})
	other, _ := s.UpsertAccount(ctx, model.Account{Person: "sam", Provider: model.ProviderGraph, DisplayName: "sam@example.com", CredentialRef: "ms", Enabled: true})
	_, _ = s.UpsertCalendar(ctx, model.Calendar{AccountID: other.ID, RemoteID: "fam", DisplayName: "Family", Enabled: true})

	got, err := s.ServedCalendars(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "Family" || got[1].Name != "Primary" {
		t.Fatalf("ServedCalendars = %+v, want Family then Primary, no disabled calendar", got)
	}
	if f := got[0]; f.Account != "sam@example.com" || f.CredentialRef != "ms" || f.RemoteID != "fam" || f.Person != "sam" {
		t.Errorf("Family = %+v", f)
	}
}
