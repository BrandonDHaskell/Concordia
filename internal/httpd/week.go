package httpd

import (
	"time"

	"github.com/bhaskell/Concordia/internal/store"
)

// weekData is the week layout: seven day columns from Sunday, with all-day
// and multi-day events laid across them as spans.
type weekData struct {
	Label      string
	ThisWeek   bool
	ThisQuery  string
	PrevQuery  string // "" when the previous week is outside the sync window
	NextQuery  string // "" when the next week is outside the sync window
	Spans      []weekSpan
	Days       []weekDay
	EventCount int
}

type weekDay struct {
	Col       int    // 1 (Sunday) to 7
	Name      string // "Sun"
	Date      string // "Sep 6"
	Today     bool
	Conflicts int
	Events    []eventRow
}

// weekSpan is an all-day or multi-day event. Col is its first day column
// (1 to 7) and Width the number of columns it covers within the week.
// Before and After mark a span that continues past the week's edge.
type weekSpan struct {
	eventRow
	Days          string // "Mon Sep 7", or "Mon Sep 7 to Wed Sep 9"
	Col, Width    int
	Before, After bool
}

// weekStart returns midnight in loc of the Sunday on or before t's date in loc.
// AddDate steps calendar days, so the result is midnight even across a DST
// change.
func weekStart(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	return day.AddDate(0, 0, -int(day.Weekday()))
}

// parseWeek returns the week holding the date key (YYYY-MM-DD, any day of the
// week), or the week holding now when key is empty or malformed.
func parseWeek(key string, loc *time.Location, now time.Time) time.Time {
	if d, err := time.ParseInLocation("2006-01-02", key, loc); err == nil {
		return weekStart(d, loc)
	}
	return weekStart(now, loc)
}

// weekKey is the week's URL value: "" for the week holding now, so the default
// page and "this week" share one URL.
func weekKey(week, now time.Time) string {
	if week.Equal(weekStart(now, week.Location())) {
		return ""
	}
	return week.Format("2006-01-02")
}

// weekBounds returns the first and last weeks that overlap the sync window.
// A zero window side is unbounded, reported as ok false.
func (s *Server) weekBounds(now time.Time) (first time.Time, firstOK bool, last time.Time, lastOK bool) {
	loc := now.Location()
	if s.cfg.WindowBack > 0 {
		first, firstOK = weekStart(now.Add(-s.cfg.WindowBack), loc), true
	}
	if s.cfg.WindowFwd > 0 {
		last, lastOK = weekStart(now.Add(s.cfg.WindowFwd), loc), true
	}
	return first, firstOK, last, lastOK
}

// clampWeek keeps week inside the sync window: nothing outside it is stored, so
// a week past it would look empty rather than unknown.
func (s *Server) clampWeek(week, now time.Time) time.Time {
	first, firstOK, last, lastOK := s.weekBounds(now)
	if firstOK && week.Before(first) {
		return first
	}
	if lastOK && week.After(last) {
		return last
	}
	return week
}

// dayIndex is the number of calendar days from the week's Sunday to the date
// (y, m, d). Counting on UTC dates keeps a 23- or 25-hour DST day from
// shifting the result.
func dayIndex(week time.Time, y int, m time.Month, d int) int {
	wy, wm, wd := week.Date()
	a := time.Date(wy, wm, wd, 0, 0, 0, 0, time.UTC)
	b := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return int(b.Sub(a).Hours() / 24)
}

// rowDays returns the first and last day index (inclusive) row covers. An
// all-day row keeps its stored dates and is never moved through a zone
// (invariant 5); its end date is exclusive. A timed row ending exactly at
// midnight does not reach into that day.
func rowDays(row store.OccurrenceRow, week time.Time, loc *time.Location) (first, last int) {
	if row.AllDay {
		sy, sm, sd := row.Start.UTC().Date()
		first = dayIndex(week, sy, sm, sd)
		last = first
		if row.End.After(row.Start) {
			ey, em, ed := row.End.UTC().Date()
			last = dayIndex(week, ey, em, ed) - 1
		}
		return first, max(first, last)
	}
	sy, sm, sd := row.Start.In(loc).Date()
	first = dayIndex(week, sy, sm, sd)
	last = first
	if row.End.After(row.Start) {
		ey, em, ed := row.End.Add(-time.Nanosecond).In(loc).Date()
		last = dayIndex(week, ey, em, ed)
	}
	return first, max(first, last)
}

// buildWeek lays rows (in sortForDisplay order, already filtered) into the
// week starting at week.
func (s *Server) buildWeek(f filter, rows []store.OccurrenceRow, conflict map[int]bool, week time.Time, loc *time.Location, now time.Time) *weekData {
	end := week.AddDate(0, 0, 6)
	wd := &weekData{
		Label:     weekLabel(week, end),
		ThisWeek:  week.Equal(weekStart(now, loc)),
		ThisQuery: f.withWeek("").query(),
		Days:      make([]weekDay, 7),
	}
	first, firstOK, last, lastOK := s.weekBounds(now)
	if prev := week.AddDate(0, 0, -7); !firstOK || !prev.Before(first) {
		wd.PrevQuery = f.withWeek(weekKey(prev, now)).query()
	}
	if next := week.AddDate(0, 0, 7); !lastOK || !next.After(last) {
		wd.NextQuery = f.withWeek(weekKey(next, now)).query()
	}
	today := dateKey(now)
	for i := range wd.Days {
		day := week.AddDate(0, 0, i)
		wd.Days[i] = weekDay{Col: i + 1, Name: day.Format("Mon"), Date: day.Format("Jan 2"), Today: dateKey(day) == today}
	}

	for i, row := range rows {
		fi, li := rowDays(row, week, loc)
		if li < 0 || fi > 6 {
			continue // overlaps the query range only through a zone edge
		}
		ev := eventRow{
			Time:       eventTime(row, loc),
			Summary:    row.Summary,
			Owner:      row.Owner,
			OwnerClass: ownerClass(row.Owner),
			Calendar:   row.CalendarName,
			Tags:       row.Tags,
			Tentative:  row.Status == "tentative",
			Conflict:   conflict[i],
		}
		wd.EventCount++
		if row.AllDay || li > fi {
			if !row.AllDay {
				ev.Time = row.Start.In(loc).Format("Mon 15:04") + " to " + row.End.In(loc).Format("Mon 15:04")
			}
			c0, c1 := max(fi, 0), min(li, 6)
			days := week.AddDate(0, 0, fi).Format("Mon Jan 2")
			if li > fi {
				days += " to " + week.AddDate(0, 0, li).Format("Mon Jan 2")
			}
			wd.Spans = append(wd.Spans, weekSpan{
				eventRow: ev, Days: days, Col: c0 + 1, Width: c1 - c0 + 1,
				Before: fi < 0, After: li > 6,
			})
			continue
		}
		wd.Days[fi].Events = append(wd.Days[fi].Events, ev)
		if conflict[i] {
			wd.Days[fi].Conflicts++
		}
	}
	return wd
}

// weekLabel formats the week's range, naming the year once unless the week
// crosses into a new one.
func weekLabel(start, end time.Time) string {
	if start.Year() != end.Year() {
		return start.Format("Jan 2, 2006") + " to " + end.Format("Jan 2, 2006")
	}
	return start.Format("Jan 2") + " to " + end.Format("Jan 2, 2006")
}
