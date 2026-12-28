package store

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
)

func calendarFixture(t *testing.T, ctx context.Context, s *Store) model.Calendar {
	t.Helper()
	acct, err := s.UpsertAccount(ctx, model.Account{
		Person: "alex", Provider: model.ProviderGoogle,
		DisplayName: "Gmail", CredentialRef: "gmail", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cal, err := s.UpsertCalendar(ctx, model.Calendar{
		AccountID: acct.ID, RemoteID: "primary", DisplayName: "Primary", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return cal
}

func inTx(t *testing.T, ctx context.Context, s *Store, fn func(tx *sql.Tx) error) {
	t.Helper()
	if err := s.WithTx(ctx, fn); err != nil {
		t.Fatalf("WithTx: %v", err)
	}
}

func TestUpsertEventRoundTrip(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)
	la := mustLoadLocation(t, "America/Los_Angeles")

	ev := model.Event{
		CalendarID: cal.ID, RemoteID: "g1", UID: "u1@google.com",
		Summary: "Standup", Location: "Room 2", Status: model.StatusConfirmed,
		Start:     time.Date(2026, 9, 10, 9, 0, 0, 0, la),
		End:       time.Date(2026, 9, 10, 9, 30, 0, 0, la),
		TZID:      "America/Los_Angeles",
		RRULE:     "FREQ=WEEKLY;BYDAY=MO",
		EXDates:   []string{"EXDATE;TZID=America/Los_Angeles:20260914T090000"},
		ETag:      `"v1"`,
		Raw:       []byte(`{"id":"g1"}`),
		UpdatedAt: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC),
	}

	var id int64
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		id, err = s.UpsertEvent(ctx, tx, ev)
		return err
	})
	if id == 0 {
		t.Fatal("UpsertEvent returned zero id")
	}

	// Update: same uid + recurrence_id -> same row.
	ev.Summary = "Standup (renamed)"
	ev.RemoteID = "g1"
	var id2 int64
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		id2, err = s.UpsertEvent(ctx, tx, ev)
		return err
	})
	if id2 != id {
		t.Errorf("update made a new row: %d != %d", id2, id)
	}

	var got []model.Event
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		got, err = s.EventsByUIDs(ctx, tx, cal.ID, []string{"u1@google.com"})
		return err
	})
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	e := got[0]
	if e.Summary != "Standup (renamed)" {
		t.Errorf("summary = %q", e.Summary)
	}
	if e.TZID != "America/Los_Angeles" || e.Start.Location().String() != "America/Los_Angeles" {
		t.Errorf("zone not restored: tzid=%q loc=%s", e.TZID, e.Start.Location())
	}
	if h, m, _ := e.Start.Clock(); h != 9 || m != 0 {
		t.Errorf("start wall clock = %02d:%02d", h, m)
	}
	if e.RRULE != "FREQ=WEEKLY;BYDAY=MO" || len(e.EXDates) != 1 {
		t.Errorf("recurrence not restored: %q %v", e.RRULE, e.EXDates)
	}
	if string(e.Raw) != `{"id":"g1"}` {
		t.Errorf("raw = %s", e.Raw)
	}
}

func TestUpsertEventAllDay(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)

	ev := model.Event{
		CalendarID: cal.ID, RemoteID: "trip", UID: "trip@google.com",
		Summary: "Trip", Status: model.StatusConfirmed, AllDay: true,
		Start: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC),
	}
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		_, err := s.UpsertEvent(ctx, tx, ev)
		return err
	})

	var got []model.Event
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		got, err = s.EventsByUIDs(ctx, tx, cal.ID, []string{"trip@google.com"})
		return err
	})
	e := got[0]
	if !e.AllDay || e.TZID != "" {
		t.Errorf("all-day flags: allDay=%v tzid=%q", e.AllDay, e.TZID)
	}
	if e.Start.Format(dateLayout) != "2026-09-14" || e.End.Format(dateLayout) != "2026-09-18" {
		t.Errorf("dates = %s .. %s", e.Start.Format(dateLayout), e.End.Format(dateLayout))
	}
	if e.Start.Location() != time.UTC {
		t.Errorf("all-day start not in UTC: %s", e.Start.Location())
	}
}

func TestUpsertEventMasterAndOverride(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)

	master := model.Event{
		CalendarID: cal.ID, RemoteID: "m", UID: "shared@google.com",
		Summary: "Series", Status: model.StatusConfirmed, RRULE: "FREQ=DAILY",
		Start: time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC),
		End:   time.Date(2026, 9, 1, 13, 0, 0, 0, time.UTC),
	}
	override := model.Event{
		CalendarID: cal.ID, RemoteID: "o", UID: "shared@google.com",
		RecurrenceID: "2026-09-05T12:00:00Z", Summary: "Moved",
		Status: model.StatusConfirmed,
		Start:  time.Date(2026, 9, 5, 15, 0, 0, 0, time.UTC),
		End:    time.Date(2026, 9, 5, 16, 0, 0, 0, time.UTC),
	}

	inTx(t, ctx, s, func(tx *sql.Tx) error {
		if _, err := s.UpsertEvent(ctx, tx, master); err != nil {
			return err
		}
		_, err := s.UpsertEvent(ctx, tx, override)
		return err
	})

	var got []model.Event
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		got, err = s.EventsByUIDs(ctx, tx, cal.ID, []string{"shared@google.com"})
		return err
	})
	if len(got) != 2 {
		t.Fatalf("got %d rows, want master + override", len(got))
	}
}

func TestTombstoneEvent(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)

	var eventID int64
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		eventID, err = s.UpsertEvent(ctx, tx, model.Event{
			CalendarID: cal.ID, RemoteID: "g1", UID: "u1", Status: model.StatusConfirmed,
			Start: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
			End:   time.Date(2026, 9, 10, 13, 0, 0, 0, time.UTC),
		})
		if err != nil {
			return err
		}
		return s.ReplaceOccurrences(ctx, tx, eventID, []model.Occurrence{{
			EventID: eventID, Owner: "alex",
			Start: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
			End:   time.Date(2026, 9, 10, 13, 0, 0, 0, time.UTC),
		}})
	})

	var uids []string
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		uids, err = s.TombstoneEvent(ctx, tx, cal.ID, "g1")
		return err
	})
	if !slices.Equal(uids, []string{"u1"}) {
		t.Errorf("TombstoneEvent uids = %q, want [u1]", uids)
	}

	n, err := s.CountOccurrences(ctx, cal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("occurrences after tombstone = %d, want 0", n)
	}

	// Second tombstone of the same (now deleted) event is a no-op.
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		got, err := s.TombstoneEvent(ctx, tx, cal.ID, "g1")
		if err != nil {
			return err
		}
		if len(got) != 0 {
			t.Errorf("re-tombstone returned uids %q, want none", got)
		}
		return nil
	})

	// Unknown remote id: no-op, no error.
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		got, err := s.TombstoneEvent(ctx, tx, cal.ID, "nope")
		if len(got) != 0 || err != nil {
			t.Errorf("TombstoneEvent(nope) = (%q, %v)", got, err)
		}
		return nil
	})
}

// seedResource stores a CalDAV-style resource: a master and two overrides
// under one remote id, each with an occurrence.
func seedResource(t *testing.T, ctx context.Context, s *Store, calID int64) {
	t.Helper()
	start := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		for _, rid := range []string{"", "2026-09-17T12:00:00Z", "2026-09-24T12:00:00Z"} {
			id, err := s.UpsertEvent(ctx, tx, model.Event{
				CalendarID: calID, RemoteID: "/cal/series.ics", UID: "series", RecurrenceID: rid,
				Status: model.StatusConfirmed, Start: start, End: start.Add(time.Hour),
			})
			if err != nil {
				return err
			}
			if err := s.ReplaceOccurrences(ctx, tx, id, []model.Occurrence{{
				EventID: id, Owner: "alex", Start: start, End: start.Add(time.Hour),
			}}); err != nil {
				return err
			}
		}
		return nil
	})
}

func liveRecurrenceIDs(t *testing.T, ctx context.Context, s *Store, calID int64) []string {
	t.Helper()
	var out []string
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		evs, err := s.EventsByUIDs(ctx, tx, calID, []string{"series"})
		for _, ev := range evs {
			if ev.DeletedAt.IsZero() {
				out = append(out, ev.RecurrenceID)
			}
		}
		return err
	})
	slices.Sort(out)
	return out
}

func TestTombstoneEventCoversEveryRowOfAResource(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)
	seedResource(t, ctx, s, cal.ID)

	var uids []string
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		uids, err = s.TombstoneEvent(ctx, tx, cal.ID, "/cal/series.ics")
		return err
	})
	if !slices.Equal(uids, []string{"series"}) {
		t.Errorf("uids = %q, want [series] once", uids)
	}
	if live := liveRecurrenceIDs(t, ctx, s, cal.ID); len(live) != 0 {
		t.Errorf("live rows after tombstone = %q, want none", live)
	}
	if n, err := s.CountOccurrences(ctx, cal.ID); err != nil || n != 0 {
		t.Errorf("occurrences = %d, %v; want 0", n, err)
	}
}

func TestTombstoneMissingKeepsOnlyListedRows(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)
	seedResource(t, ctx, s, cal.ID)

	keep := []model.Event{
		{UID: "series"},
		{UID: "series", RecurrenceID: "2026-09-24T12:00:00Z"},
	}
	var uids []string
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		uids, err = s.TombstoneMissing(ctx, tx, cal.ID, "/cal/series.ics", keep)
		return err
	})
	if !slices.Equal(uids, []string{"series"}) {
		t.Errorf("uids = %q, want [series]", uids)
	}
	want := []string{"", "2026-09-24T12:00:00Z"}
	if live := liveRecurrenceIDs(t, ctx, s, cal.ID); !slices.Equal(live, want) {
		t.Errorf("live rows = %q, want %q", live, want)
	}
	if n, err := s.CountOccurrences(ctx, cal.ID); err != nil || n != 2 {
		t.Errorf("occurrences = %d, %v; want 2, the pruned row's cleared", n, err)
	}

	// Nothing missing: no-op.
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		got, err := s.TombstoneMissing(ctx, tx, cal.ID, "/cal/series.ics", keep)
		if len(got) != 0 || err != nil {
			t.Errorf("second TombstoneMissing = (%q, %v), want none", got, err)
		}
		return nil
	})
}

func TestReplaceOccurrences(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)

	var eventID int64
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		eventID, err = s.UpsertEvent(ctx, tx, model.Event{
			CalendarID: cal.ID, RemoteID: "g1", UID: "u1", Status: model.StatusConfirmed,
			Start: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), AllDay: true,
			End: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC),
		})
		return err
	})

	mk := func(day int) model.Occurrence {
		return model.Occurrence{
			EventID: eventID, AllDay: true, Owner: "alex", Summary: "Bin day",
			Start: time.Date(2026, 9, day, 0, 0, 0, 0, time.UTC),
			End:   time.Date(2026, 9, day+1, 0, 0, 0, 0, time.UTC),
		}
	}

	inTx(t, ctx, s, func(tx *sql.Tx) error {
		return s.ReplaceOccurrences(ctx, tx, eventID, []model.Occurrence{mk(2), mk(9), mk(16)})
	})
	if n, _ := s.CountOccurrences(ctx, cal.ID); n != 3 {
		t.Fatalf("after first replace = %d, want 3", n)
	}

	inTx(t, ctx, s, func(tx *sql.Tx) error {
		return s.ReplaceOccurrences(ctx, tx, eventID, []model.Occurrence{mk(2)})
	})
	if n, _ := s.CountOccurrences(ctx, cal.ID); n != 1 {
		t.Fatalf("after shrink = %d, want 1", n)
	}

	var startUTC, startLocal string
	var isAllDay int
	if err := s.db.QueryRow(
		`SELECT start_utc, start_local, is_all_day FROM occurrences`).Scan(&startUTC, &startLocal, &isAllDay); err != nil {
		t.Fatal(err)
	}
	if startUTC != "2026-09-02" || startLocal != "2026-09-02" || isAllDay != 1 {
		t.Errorf("all-day occurrence stored as instant: utc=%q local=%q allDay=%d", startUTC, startLocal, isAllDay)
	}

	inTx(t, ctx, s, func(tx *sql.Tx) error {
		return s.ReplaceOccurrences(ctx, tx, eventID, nil)
	})
	if n, _ := s.CountOccurrences(ctx, cal.ID); n != 0 {
		t.Fatalf("after clear = %d, want 0", n)
	}
}

func mustLoadLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("zone %s unavailable: %v", name, err)
	}
	return loc
}

// A Graph full sync passes one uid per occurrence, so the lookup must cope
// with more uids than SQLite allows bound parameters (32766).
func TestEventsByUIDsBeyondParameterLimit(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)

	const n = 40000
	uids := make([]string, 0, n+1)
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		for i := range n {
			uid := fmt.Sprintf("u%05d@graph", i)
			uids = append(uids, uid)
			if _, err := s.UpsertEvent(ctx, tx, model.Event{
				CalendarID: cal.ID, RemoteID: uid, UID: uid,
				Status: model.StatusConfirmed,
				Start:  time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC),
				End:    time.Date(2026, 9, 1, 13, 0, 0, 0, time.UTC),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	// A repeated uid must not return its row twice.
	uids = append(uids, uids[0])

	var got []model.Event
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		got, err = s.EventsByUIDs(ctx, tx, cal.ID, uids)
		return err
	})
	if len(got) != n {
		t.Fatalf("got %d events, want %d", len(got), n)
	}
	seen := make(map[string]bool, n)
	for _, ev := range got {
		if seen[ev.UID] {
			t.Fatalf("uid %s returned twice", ev.UID)
		}
		seen[ev.UID] = true
	}
}

func TestPurgeTombstones(t *testing.T) {
	s, ctx := migratedStore(t)
	cal := calendarFixture(t, ctx, s)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)

	inTx(t, ctx, s, func(tx *sql.Tx) error {
		for _, ev := range []model.Event{
			{RemoteID: "old", UID: "old", DeletedAt: now.AddDate(0, 0, -90)},
			{RemoteID: "recent", UID: "recent", DeletedAt: now.AddDate(0, 0, -1)},
			{RemoteID: "live", UID: "live"},
		} {
			ev.CalendarID, ev.Start, ev.End = cal.ID, start, start.Add(time.Hour)
			if _, err := s.UpsertEvent(ctx, tx, ev); err != nil {
				return err
			}
		}
		return nil
	})

	var purged int
	inTx(t, ctx, s, func(tx *sql.Tx) error {
		var err error
		purged, err = s.PurgeTombstones(ctx, tx, cal.ID, now.AddDate(0, 0, -60))
		return err
	})
	if purged != 1 {
		t.Errorf("purged = %d, want 1", purged)
	}

	var left []string
	rows, err := s.db.QueryContext(ctx, `SELECT remote_id FROM events WHERE calendar_id = ? ORDER BY remote_id`, cal.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatal(err)
		}
		left = append(left, r)
	}
	if strings.Join(left, ",") != "live,recent" {
		t.Errorf("remaining = %v, want [live recent]", left)
	}
}
