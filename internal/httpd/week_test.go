package httpd

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/slug"
	"github.com/bhaskell/Concordia/internal/store"
)

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Skipf("zone %s not available: %v", name, err)
	}
	return loc
}

func TestWeekStartIsLocalSunday(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	tests := []struct {
		name string
		at   time.Time
		want string
	}{
		{"sunday itself", time.Date(2026, 9, 6, 0, 0, 0, 0, la), "2026-09-06"},
		{"saturday late", time.Date(2026, 9, 12, 23, 30, 0, 0, la), "2026-09-06"},
		// 23:30 Saturday in Los Angeles is already Sunday in UTC.
		{"saturday late, given in utc", time.Date(2026, 9, 13, 6, 30, 0, 0, time.UTC), "2026-09-06"},
		{"week crossing a month", time.Date(2026, 10, 1, 12, 0, 0, 0, la), "2026-09-27"},
		{"dst starts that sunday", time.Date(2026, 3, 10, 12, 0, 0, 0, la), "2026-03-08"},
		{"dst ends that sunday", time.Date(2026, 11, 5, 12, 0, 0, 0, la), "2026-11-01"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := weekStart(tt.at, la)
			if got.Format("2006-01-02") != tt.want || got.Hour() != 0 || got.Minute() != 0 || got.Location() != la {
				t.Errorf("weekStart(%v) = %v, want local midnight of %s", tt.at, got, tt.want)
			}
			if next := got.AddDate(0, 0, 7); next.Hour() != 0 || next.Weekday() != time.Sunday {
				t.Errorf("next week starts %v, want midnight Sunday", next)
			}
		})
	}
}

func TestParseWeekSnapsToSunday(t *testing.T) {
	now := fixedNow()
	if got := parseWeek("2026-09-10", time.UTC, now); got.Format("2006-01-02") != "2026-09-06" {
		t.Errorf("parseWeek(Thursday) = %v, want that week's Sunday", got)
	}
	for _, bad := range []string{"", "next", "2026-13-01"} {
		if got := parseWeek(bad, time.UTC, now); !got.Equal(weekStart(now, time.UTC)) {
			t.Errorf("parseWeek(%q) = %v, want this week", bad, got)
		}
	}
}

func TestRowDays(t *testing.T) {
	la := mustLoad(t, "America/Los_Angeles")
	week := time.Date(2026, 3, 8, 0, 0, 0, 0, la) // DST starts this Sunday
	utcDay := func(d int) time.Time { return time.Date(2026, 3, d, 0, 0, 0, 0, time.UTC) }
	at := func(d, h int) time.Time { return time.Date(2026, 3, d, h, 0, 0, 0, la) }

	tests := []struct {
		name        string
		row         store.OccurrenceRow
		first, last int
	}{
		// Stored as the date Mar 9; in Los Angeles that UTC midnight is still
		// Mar 8, which must not pull it back a day (invariant 5).
		{"all-day keeps its date", store.OccurrenceRow{AllDay: true, Start: utcDay(9), End: utcDay(10)}, 1, 1},
		{"multi-day all-day, end exclusive", store.OccurrenceRow{AllDay: true, Start: utcDay(9), End: utcDay(12)}, 1, 3},
		{"timed on saturday after the dst change", store.OccurrenceRow{Start: at(14, 22), End: at(14, 23)}, 6, 6},
		{"timed ending at midnight stays on its day", store.OccurrenceRow{Start: at(10, 22), End: at(11, 0)}, 2, 2},
		{"timed overnight spans two days", store.OccurrenceRow{Start: at(10, 22), End: at(11, 2)}, 2, 3},
		{"starts the week before", store.OccurrenceRow{AllDay: true, Start: utcDay(5), End: utcDay(10)}, -3, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, last := rowDays(tt.row, week, la)
			if first != tt.first || last != tt.last {
				t.Errorf("rowDays = %d..%d, want %d..%d", first, last, tt.first, tt.last)
			}
		})
	}
}

func TestBuildWeekSpansAndDays(t *testing.T) {
	s := webServer(t)
	week := time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC)
	utcDay := func(d int) time.Time { return time.Date(2026, 9, d, 0, 0, 0, 0, time.UTC) }
	at := func(d, h int) time.Time { return time.Date(2026, 9, d, h, 0, 0, 0, time.UTC) }
	rows := []store.OccurrenceRow{
		{Summary: "Camp", Owner: "sam", AllDay: true, Start: utcDay(3), End: utcDay(9)},    // from last week
		{Summary: "Trip", Owner: "alex", AllDay: true, Start: utcDay(11), End: utcDay(15)}, // into next week
		{Summary: "Standup", Owner: "alex", Start: at(7, 9), End: at(7, 10)},
		{Summary: "Flight", Owner: "alex", Start: at(8, 22), End: at(9, 6)},
	}
	sortForDisplay(rows, time.UTC)
	wd := s.buildWeek(filter{}, rows, markConflicts(rows), week, time.UTC, fixedNow())

	if len(wd.Days) != 7 || wd.Days[0].Name != "Sun" || !wd.Days[0].Today || wd.Days[6].Name != "Sat" {
		t.Fatalf("days = %+v, want Sun (today) to Sat", wd.Days)
	}
	spans := map[string]weekSpan{}
	for _, sp := range wd.Spans {
		spans[sp.Summary] = sp
	}
	if c := spans["Camp"]; c.Col != 1 || c.Width != 3 || !c.Before || c.After {
		t.Errorf("Camp = col %d width %d before %v after %v, want 1, 3, clipped at the start", c.Col, c.Width, c.Before, c.After)
	}
	if tr := spans["Trip"]; tr.Col != 6 || tr.Width != 2 || tr.Before || !tr.After {
		t.Errorf("Trip = col %d width %d before %v after %v, want 6, 2, clipped at the end", tr.Col, tr.Width, tr.Before, tr.After)
	}
	if f, ok := spans["Flight"]; !ok || f.Col != 3 || f.Width != 2 {
		t.Errorf("overnight Flight = %+v, want a span over Tue and Wed", f)
	}
	if ev := wd.Days[1].Events; len(ev) != 1 || ev[0].Summary != "Standup" || ev[0].Time != "09:00" {
		t.Errorf("Monday = %+v, want Standup at 09:00", ev)
	}
	if wd.EventCount != 4 {
		t.Errorf("EventCount = %d, want 4", wd.EventCount)
	}
	if wd.Label != "Sep 6 to Sep 12, 2026" {
		t.Errorf("Label = %q", wd.Label)
	}
}

func TestWeekPageAndNavigation(t *testing.T) {
	s := webServer(t)
	body := do(t, s, http.MethodGet, "/", nil).Body.String()
	for _, want := range []string{"Sep 6 to Sep 12, 2026", "Standup", "Soccer", "Trip", `hx-get="/view?week=2026-09-13"`, `hx-get="/view?week=2026-08-30"`} {
		if !strings.Contains(body, want) {
			t.Errorf("week page missing %q", want)
		}
	}
	if strings.Contains(body, ">this week<") {
		t.Error("this week link shown on this week")
	}

	next := do(t, s, http.MethodGet, "/view?week=2026-09-16", nil).Body.String()
	if !strings.Contains(next, "Sep 13 to Sep 19, 2026") || strings.Contains(next, "Standup") {
		t.Errorf("week=2026-09-16 should show Sep 13 to 19 without this week's events:\n%s", next)
	}
	if !strings.Contains(next, ">this week<") {
		t.Error("no this week link on another week")
	}
	// The default page and "this week" share one URL.
	if strings.Contains(do(t, s, http.MethodGet, "/view?week=2026-09-09", nil).Body.String(), "week=2026-09-06") {
		t.Error("this week's own Sunday leaked into a URL")
	}
}

func TestWeekNavigationStopsAtTheSyncWindow(t *testing.T) {
	s := webServer(t)
	s.cfg.WindowBack = 3 * 24 * time.Hour // back to Thu Sep 3: the week of Aug 30
	s.cfg.WindowFwd = 10 * 24 * time.Hour // to Wed Sep 16: the week of Sep 13

	first := do(t, s, http.MethodGet, "/view?week=2026-08-30", nil).Body.String()
	if strings.Contains(first, "week=2026-08-23") || !strings.Contains(first, `disabled" title="outside the sync window">&larr; prev`) {
		t.Errorf("first week in the window should have no prev link:\n%s", first)
	}
	last := do(t, s, http.MethodGet, "/view?week=2026-09-13", nil).Body.String()
	if strings.Contains(last, "week=2026-09-20") || !strings.Contains(last, `disabled" title="outside the sync window">next &rarr;`) {
		t.Errorf("last week in the window should have no next link:\n%s", last)
	}
	// A week past the window shows the nearest week inside it.
	far := do(t, s, http.MethodGet, "/view?week=2027-06-01", nil).Body.String()
	if !strings.Contains(far, "Sep 13 to Sep 19, 2026") {
		t.Errorf("week past the window not clamped:\n%s", far)
	}
}

// calendarKey returns the filter key of the named calendar in webServer's store.
func calendarKey(t *testing.T, s *Server, name string) string {
	t.Helper()
	cals, err := s.cfg.Store.ServedCalendars(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cals {
		if c.Name == name {
			return slug.Calendar(c.CredentialRef, c.RemoteID)
		}
	}
	t.Fatalf("no calendar %q", name)
	return ""
}

func TestMultiSelectFilters(t *testing.T) {
	s := webServer(t)
	// Work (alex): Standup. Family (sam's account): Soccer (sam), Trip (alex), Dentist (sam).
	work, family := calendarKey(t, s, "Work"), calendarKey(t, s, "Family")

	tests := []struct {
		name       string
		query      string
		show, hide []string
	}{
		{"no filter", "", []string{"Standup", "Soccer", "Trip", "Dentist"}, nil},
		{"one person, old link", "owner=sam", []string{"Soccer", "Dentist"}, []string{"Standup", "Trip"}},
		{"two people", "owner=sam&owner=alex", []string{"Standup", "Soccer", "Trip", "Dentist"}, nil},
		{"one calendar", "calendar=" + work, []string{"Standup"}, []string{"Soccer", "Trip", "Dentist"}},
		{"two calendars", "calendar=" + work + "&calendar=" + family, []string{"Standup", "Soccer", "Trip", "Dentist"}, nil},
		{"person and calendar", "owner=alex&calendar=" + family, []string{"Trip"}, []string{"Standup", "Soccer", "Dentist"}},
		{"stale calendar key is ignored", "calendar=c-0000000000", []string{"Standup", "Soccer", "Trip", "Dentist"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, layout := range []string{"", "&layout=list"} {
				body := do(t, s, http.MethodGet, "/view?"+tt.query+layout, nil).Body.String()
				for _, want := range tt.show {
					if !strings.Contains(body, want) {
						t.Errorf("%s%s: %q missing", tt.query, layout, want)
					}
				}
				for _, bad := range tt.hide {
					if strings.Contains(body, ">"+bad+"<") {
						t.Errorf("%s%s: %q shown", tt.query, layout, bad)
					}
				}
			}
		})
	}
}

func TestToggledKeepsOtherSelections(t *testing.T) {
	f := parseFilter(url.Values{"owner": {"sam"}, "calendar": {"c-b"}, "week": {"2026-09-13"}})

	on := f.toggled("owner", "alex")
	if !slices.Equal(on.Owners, []string{"alex", "sam"}) || !slices.Equal(on.Calendars, []string{"c-b"}) {
		t.Errorf("toggling alex on = %+v", on)
	}
	if q := on.query(); q != "?calendar=c-b&owner=alex&owner=sam&week=2026-09-13" {
		t.Errorf("query = %q", q)
	}
	off := on.toggled("owner", "sam")
	if !slices.Equal(off.Owners, []string{"alex"}) || !slices.Equal(on.Owners, []string{"alex", "sam"}) {
		t.Errorf("toggling sam off = %v, and must not change the original (%v)", off.Owners, on.Owners)
	}
	if c := f.toggled("calendar", "c-a"); !slices.Equal(c.Calendars, []string{"c-a", "c-b"}) {
		t.Errorf("toggling a calendar on = %v", c.Calendars)
	}
	// Duplicates and empty values in a hand-edited URL collapse.
	if g := parseFilter(url.Values{"owner": {"sam", "", "sam"}}); !slices.Equal(g.Owners, []string{"sam"}) {
		t.Errorf("owners = %v, want [sam]", g.Owners)
	}
}

func TestCalendarChipsAndEventDetails(t *testing.T) {
	s := webServer(t)
	work := calendarKey(t, s, "Work")
	body := do(t, s, http.MethodGet, "/view", nil).Body.String()

	// Each calendar chip names the calendar and its account.
	for _, want := range []string{`Work<span class="chip-detail">G</span>`, `Family<span class="chip-detail">K</span>`} {
		if !strings.Contains(body, want) {
			t.Errorf("calendar chip missing %q", want)
		}
	}
	// An event's details name the person, then the calendar.
	if !strings.Contains(body, `<span class="who">alex</span><span class="cal">Work</span>`) {
		t.Errorf("Standup details should read alex, Work:\n%s", body)
	}

	active := do(t, s, http.MethodGet, "/view?calendar="+work, nil).Body.String()
	if !strings.Contains(active, `class="chip active owner-`) {
		t.Errorf("selected calendar chip not active:\n%s", active)
	}
	// Its chip turns the filter off again.
	if !strings.Contains(active, `hx-get="/view"`) {
		t.Error("no way back to the unfiltered page")
	}
}
