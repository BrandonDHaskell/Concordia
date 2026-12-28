package syncer

import (
	"slices"
	"strings"
	"testing"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/normalize"
	"github.com/bhaskell/Concordia/internal/provider"
)

// A CalDAV resource holds a recurring master and its overrides under one href.

const resourceHref = "/123/calendars/home/standup.ics"

const masterVEVENT = `BEGIN:VEVENT
UID:standup@example.com
DTSTAMP:20260901T000000Z
DTSTART;TZID=America/Los_Angeles:20260907T100000
DTEND;TZID=America/Los_Angeles:20260907T103000
RRULE:FREQ=WEEKLY;BYDAY=MO
SUMMARY:Standup
END:VEVENT
`

// movedVEVENT moves the Sep 14 instance to Tuesday Sep 15.
const movedVEVENT = `BEGIN:VEVENT
UID:standup@example.com
DTSTAMP:20260901T000000Z
RECURRENCE-ID;TZID=America/Los_Angeles:20260914T100000
DTSTART;TZID=America/Los_Angeles:20260915T100000
DTEND;TZID=America/Los_Angeles:20260915T103000
SUMMARY:Standup (moved)
END:VEVENT
`

func resource(vevents ...string) string {
	return "BEGIN:VCALENDAR\nVERSION:2.0\nPRODID:-//Example//Test//EN\n" +
		strings.Join(vevents, "") + "END:VCALENDAR\n"
}

func liveRows(t *testing.T, sy *Syncer, calID int64) []string {
	t.Helper()
	rows, err := sy.Store.DB().Query(`
		SELECT recurrence_id FROM events
		WHERE calendar_id = ? AND deleted_at IS NULL ORDER BY recurrence_id`, calID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err != nil {
			t.Fatal(err)
		}
		out = append(out, rid)
	}
	return out
}

var (
	withMove    = []string{"2026-09-07", "2026-09-15", "2026-09-21", "2026-09-28"}
	withoutMove = []string{"2026-09-07", "2026-09-14", "2026-09-21", "2026-09-28"}
)

func syncSteps(t *testing.T, steps ...step) (*Syncer, model.Calendar, func()) {
	t.Helper()
	sy, ctx, cal := newSyncer(t)
	p := &scriptedProvider{steps: steps}
	run := func() {
		t.Helper()
		if _, err := sy.Calendar(ctx, p, normalize.Event, cal, model.ProviderICloud, "alex"); err != nil {
			t.Fatalf("Calendar: %v", err)
		}
		cal.SyncToken = steps[p.i-1].token
	}
	run()
	if got := occurrenceDates(t, sy.Store, ctx, cal.ID); !slices.Equal(got, withMove) {
		t.Fatalf("after first sync dates = %q, want %q", got, withMove)
	}
	return sy, cal, run
}

func initial() step {
	return step{
		delta: provider.Delta{Changed: []provider.RawEvent{changed(resourceHref, resource(masterVEVENT, movedVEVENT))}},
		token: "T1",
	}
}

func TestResourceOverrideRevertedUpstream(t *testing.T) {
	sy, cal, run := syncSteps(t, initial(), step{
		delta: provider.Delta{Changed: []provider.RawEvent{changed(resourceHref, resource(masterVEVENT))}},
		token: "T2",
	})
	run()
	if got := occurrenceDates(t, sy.Store, t.Context(), cal.ID); !slices.Equal(got, withoutMove) {
		t.Errorf("dates = %q, want %q (the moved instance back on Monday)", got, withoutMove)
	}
	if got := liveRows(t, sy, cal.ID); !slices.Equal(got, []string{""}) {
		t.Errorf("live rows = %q, want only the master", got)
	}
}

func TestResourceDeletedUpstreamRemovesEveryRow(t *testing.T) {
	sy, cal, run := syncSteps(t, initial(), step{
		delta: provider.Delta{Deleted: []string{resourceHref}},
		token: "T2",
	})
	run()
	if got := occurrenceDates(t, sy.Store, t.Context(), cal.ID); len(got) != 0 {
		t.Errorf("dates = %q, want none", got)
	}
	if got := liveRows(t, sy, cal.ID); len(got) != 0 {
		t.Errorf("live rows = %q, want none", got)
	}
}

func TestResourceFullResyncDropsRemovedOverride(t *testing.T) {
	sy, cal, run := syncSteps(t, initial(), step{
		delta: provider.Delta{
			Changed:    []provider.RawEvent{changed(resourceHref, resource(masterVEVENT))},
			FullResync: true,
		},
		token: "T2",
	})
	run()
	if got := occurrenceDates(t, sy.Store, t.Context(), cal.ID); !slices.Equal(got, withoutMove) {
		t.Errorf("dates = %q, want %q", got, withoutMove)
	}
}

func TestResourceThatFailsToParseKeepsStoredParts(t *testing.T) {
	sy, cal, run := syncSteps(t, initial(), step{
		delta: provider.Delta{Changed: []provider.RawEvent{changed(resourceHref, "BEGIN:VCALENDAR\nnot ical\n")}},
		token: "T2",
	})
	run()
	if got := occurrenceDates(t, sy.Store, t.Context(), cal.ID); !slices.Equal(got, withMove) {
		t.Errorf("dates = %q, want %q (stored version kept)", got, withMove)
	}
}

func TestResourceEXDATERemovesInstance(t *testing.T) {
	withEXDATE := strings.Replace(masterVEVENT, "SUMMARY:Standup\n",
		"EXDATE;TZID=America/Los_Angeles:20260921T100000\nSUMMARY:Standup\n", 1)
	sy, cal, run := syncSteps(t, initial(), step{
		delta: provider.Delta{Changed: []provider.RawEvent{changed(resourceHref, resource(withEXDATE, movedVEVENT))}},
		token: "T2",
	})
	run()
	want := []string{"2026-09-07", "2026-09-15", "2026-09-28"}
	if got := occurrenceDates(t, sy.Store, t.Context(), cal.ID); !slices.Equal(got, want) {
		t.Errorf("dates = %q, want %q", got, want)
	}
}
