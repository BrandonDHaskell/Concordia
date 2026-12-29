package httpd

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"time"

	"github.com/bhaskell/Concordia/internal/slug"
	"github.com/bhaskell/Concordia/internal/store"
	"github.com/bhaskell/Concordia/internal/views"
)

// filter is the web view's query state. Owners and Calendars hold any number
// of values: an occurrence matches when its owner is one of Owners and its
// calendar one of Calendars, and an empty list does not filter.
type filter struct {
	Owners    []string // sorted, no duplicates
	Calendars []string // slug.Calendar keys, sorted, no duplicates
	Tag       string
	View      string
	Layout    string // "" (week), "list", or "columns"
	Days      int    // length of the list and columns layouts
	Week      string // the week layout's Sunday as YYYY-MM-DD; "" is this week
}

const defaultDays = 14

func parseFilter(q url.Values) filter {
	f := filter{
		Owners:    setOf(q["owner"]),
		Calendars: setOf(q["calendar"]),
		Tag:       q.Get("tag"),
		View:      q.Get("view"),
		Days:      defaultDays,
		Week:      q.Get("week"),
	}
	switch q.Get("layout") {
	case "list", "columns":
		f.Layout = q.Get("layout")
	}
	if d := q.Get("days"); d != "" {
		if n, err := parsePositiveInt(d); err == nil && n <= 400 {
			f.Days = n
		}
	}
	return f
}

// setOf returns the non-empty values of vs, sorted and without duplicates.
func setOf(vs []string) []string {
	var out []string
	for _, v := range vs {
		if v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// query renders f as a "?..." string, or "" when it is all defaults.
func (f filter) query() string {
	v := url.Values{}
	for _, o := range f.Owners {
		v.Add("owner", o)
	}
	for _, c := range f.Calendars {
		v.Add("calendar", c)
	}
	if f.Tag != "" {
		v.Set("tag", f.Tag)
	}
	if f.View != "" {
		v.Set("view", f.View)
	}
	if f.Layout != "" {
		v.Set("layout", f.Layout)
	}
	if f.Layout != "" && f.Days != defaultDays {
		v.Set("days", fmt.Sprint(f.Days))
	}
	if f.Layout == "" && f.Week != "" {
		v.Set("week", f.Week)
	}
	if len(v) == 0 {
		return ""
	}
	return "?" + v.Encode()
}

// toggled returns f with value switched on or off for param. For owner and
// calendar it adds or removes value and keeps the others; for tag and view it
// sets value, or clears it if it is already set.
func (f filter) toggled(param, value string) filter {
	set := func(cur *string) {
		if *cur == value {
			*cur = ""
		} else {
			*cur = value
		}
	}
	flip := func(cur []string) []string {
		if i := slices.Index(cur, value); i >= 0 {
			return slices.Delete(slices.Clone(cur), i, i+1)
		}
		return setOf(append(slices.Clone(cur), value))
	}
	switch param {
	case "owner":
		f.Owners = flip(f.Owners)
	case "calendar":
		f.Calendars = flip(f.Calendars)
	case "tag":
		set(&f.Tag)
	case "view":
		set(&f.View)
	}
	return f
}

// cleared returns f without its owner, calendar, tag, and view filters,
// keeping the layout and the window it shows.
func (f filter) cleared() filter {
	f.Owners, f.Calendars, f.Tag, f.View = nil, nil, "", ""
	return f
}

// active counts the filters f applies.
func (f filter) active() int {
	n := len(f.Owners) + len(f.Calendars)
	if f.Tag != "" {
		n++
	}
	if f.View != "" {
		n++
	}
	return n
}

// withLayout returns f showing layout.
func (f filter) withLayout(layout string) filter {
	f.Layout = layout
	return f
}

// withWeek returns f showing the week starting on the Sunday key ("" for this
// week).
func (f filter) withWeek(key string) filter {
	f.Week = key
	return f
}

// --- template data ---

type pageData struct {
	Title    string
	Layouts  []chip // week, list, columns
	Columns  bool
	Week     *weekData // set for the week layout
	Degraded []store.CalendarStatus
	Chips    chipSet
	// Active counts the filters in use, for the filters button on narrow
	// screens, where the panel is folded away; ClearQuery turns them all off.
	Active     int
	ClearQuery string
	Agenda     agendaData
	Days       []dayColumns
}

type dayColumns struct {
	Label     string
	Today     bool
	Conflicts int
	People    []personColumn
}

type personColumn struct {
	Name       string
	OwnerClass string
	Events     []eventRow
}

type chipSet struct {
	Owners    []chip
	Calendars []chip
	Views     []chip
	Tags      []chip
}

// chipGroup is one titled list of chips in the filters panel.
type chipGroup struct {
	Label string
	Chips []chip
}

// Groups lists the chip groups in panel order, leaving out empty ones.
func (cs chipSet) Groups() []chipGroup {
	var out []chipGroup
	for _, g := range []chipGroup{
		{"Who", cs.Owners}, {"Calendar", cs.Calendars}, {"View", cs.Views}, {"Tag", cs.Tags},
	} {
		if len(g.Chips) > 0 {
			out = append(out, g)
		}
	}
	return out
}

type chip struct {
	Label  string
	Detail string // shown after the label, for a calendar its account
	Query  string
	Active bool
	Class  string
}

type agendaData struct {
	Days []dayGroup
}

type dayGroup struct {
	Label     string
	Today     bool
	Conflicts int
	Events    []eventRow
}

type eventRow struct {
	Time       string
	Summary    string
	Owner      string
	OwnerClass string
	Calendar   string
	Tags       []string
	Tentative  bool
	Conflict   bool
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request)    { s.renderWeb(w, r, "layout") }
func (s *Server) handleViewFrag(w http.ResponseWriter, r *http.Request) { s.renderWeb(w, r, "view") }

func (s *Server) renderWeb(w http.ResponseWriter, r *http.Request, tmpl string) {
	f := parseFilter(r.URL.Query())
	loc := s.displayLoc()
	now := s.now().In(loc)

	var from, to time.Time
	var week time.Time
	if f.Layout == "" {
		week = s.clampWeek(parseWeek(f.Week, loc, now), now)
		f.Week = weekKey(week, now)
		from, to = week, week.AddDate(0, 0, 7)
	} else {
		from = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
		to = from.AddDate(0, 0, f.Days)
	}

	rows, err := s.cfg.Store.Occurrences(r.Context(), store.OccurrenceQuery{From: from, To: to, Loc: loc})
	if err != nil {
		s.log.Error("web query failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	cals, err := s.cfg.Store.ServedCalendars(r.Context())
	if err != nil {
		s.log.Error("web calendars query failed", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	keyOf := make(map[int64]string, len(cals))
	served := make(map[string]bool, len(cals))
	for _, c := range cals {
		k := slug.Calendar(c.CredentialRef, c.RemoteID)
		keyOf[c.ID], served[k] = k, true
	}
	// A key from an old bookmark for a calendar no longer served would
	// otherwise filter everything out with no chip left to clear it.
	f.Calendars = slices.DeleteFunc(f.Calendars, func(k string) bool { return !served[k] })

	var pred views.Predicate
	if f.View != "" {
		pred = s.webViewPredicate(f.View)
	}

	tagSet := map[string]struct{}{}
	var shown []store.OccurrenceRow
	for _, row := range rows {
		for _, t := range row.Tags {
			tagSet[t] = struct{}{}
		}
		if len(f.Owners) > 0 && !slices.Contains(f.Owners, row.Owner) {
			continue
		}
		if len(f.Calendars) > 0 && !slices.Contains(f.Calendars, keyOf[row.CalendarID]) {
			continue
		}
		if f.Tag != "" && !hasTag(row.Tags, f.Tag) {
			continue
		}
		if pred != nil && !pred(views.Subject{Owner: row.Owner, Tags: row.Tags}) {
			continue
		}
		shown = append(shown, row)
	}

	sortForDisplay(shown, loc)

	degraded, err := s.cfg.Store.FailingCalendars(r.Context())
	if err != nil {
		s.log.Warn("web: failing-calendars query", "err", err)
	}

	conflicts := markConflicts(shown)
	data := pageData{
		Title:    "Concordia",
		Layouts:  layoutChips(f),
		Columns:  f.Layout == "columns",
		Degraded: degraded,
		Chips:    s.buildChips(f, tagSet, cals),

		Active:     f.active(),
		ClearQuery: f.cleared().query(),
	}
	switch f.Layout {
	case "":
		data.Week = s.buildWeek(f, shown, conflicts, week, loc, now)
	case "columns":
		data.Days = groupByDayColumns(shown, conflicts, s.people(), loc, now)
	default:
		data.Agenda = agendaData{Days: groupByDay(shown, conflicts, loc, now)}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, tmpl, data); err != nil {
		s.log.Error("web render failed", "err", err)
	}
}

func layoutChips(f filter) []chip {
	out := make([]chip, 0, 3)
	for _, l := range []struct{ name, label string }{{"", "week"}, {"list", "list"}, {"columns", "columns"}} {
		out = append(out, chip{
			Label:  l.label,
			Query:  f.withLayout(l.name).query(),
			Active: f.Layout == l.name,
		})
	}
	return out
}

func (s *Server) buildChips(f filter, tagSet map[string]struct{}, cals []store.ServedCalendar) chipSet {
	var cs chipSet
	for _, feed := range s.cfg.Feeds {
		switch {
		case feed.Owner != "":
			cs.Owners = append(cs.Owners, chip{
				Label:  feed.Owner,
				Query:  f.toggled("owner", feed.Owner).query(),
				Active: slices.Contains(f.Owners, feed.Owner),
				Class:  ownerClass(feed.Owner),
			})
		case feed.Predicate != nil:
			cs.Views = append(cs.Views, chip{
				Label:  feed.Name,
				Query:  f.toggled("view", feed.Name).query(),
				Active: f.View == feed.Name,
			})
		}
	}
	for _, c := range cals {
		key := slug.Calendar(c.CredentialRef, c.RemoteID)
		cs.Calendars = append(cs.Calendars, chip{
			Label:  c.Name,
			Detail: c.Account,
			Query:  f.toggled("calendar", key).query(),
			Active: slices.Contains(f.Calendars, key),
			Class:  ownerClass(c.Person),
		})
	}
	tags := make([]string, 0, len(tagSet))
	for t := range tagSet {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	for _, t := range tags {
		cs.Tags = append(cs.Tags, chip{
			Label:  t,
			Query:  f.toggled("tag", t).query(),
			Active: f.Tag == t,
		})
	}
	return cs
}

func (s *Server) webViewPredicate(name string) views.Predicate {
	for _, feed := range s.cfg.Feeds {
		if feed.Owner == "" && feed.Predicate != nil && feed.Name == name {
			return feed.Predicate
		}
	}
	return nil
}

// people returns the household members, in config order, from the person feeds.
func (s *Server) people() []string {
	var out []string
	for _, feed := range s.cfg.Feeds {
		if feed.Owner != "" {
			out = append(out, feed.Owner)
		}
	}
	return out
}

// groupByDayColumns lays each day out as one column per person. rows must be
// in sortForDisplay order; conflict is keyed by index into rows.
func groupByDayColumns(rows []store.OccurrenceRow, conflict map[int]bool, people []string, loc *time.Location, now time.Time) []dayColumns {
	today := dateKey(now)
	tomorrow := dateKey(now.AddDate(0, 0, 1))

	colIndex := make(map[string]int, len(people))
	for i, p := range people {
		colIndex[p] = i
	}

	var days []dayColumns
	var cur *dayColumns
	var curKey string
	for i, row := range rows {
		local := displayDay(row, loc)
		key := dateKey(local)
		if cur == nil || key != curKey {
			label := local.Format("Mon Jan 2")
			switch key {
			case today:
				label = "Today"
			case tomorrow:
				label = "Tomorrow"
			}
			cols := make([]personColumn, len(people))
			for j, p := range people {
				cols[j] = personColumn{Name: p, OwnerClass: ownerClass(p)}
			}
			days = append(days, dayColumns{Label: label, Today: key == today, People: cols})
			cur = &days[len(days)-1]
			curKey = key
		}

		ci, ok := colIndex[row.Owner]
		if !ok {
			continue // an owner with no configured person column
		}
		cur.People[ci].Events = append(cur.People[ci].Events, eventRow{
			Time:      eventTime(row, loc),
			Summary:   row.Summary,
			Owner:     row.Owner,
			Calendar:  row.CalendarName,
			Tags:      row.Tags,
			Tentative: row.Status == "tentative",
			Conflict:  conflict[i],
		})
		if conflict[i] {
			cur.Conflicts++
		}
	}
	return days
}

func groupByDay(rows []store.OccurrenceRow, conflict map[int]bool, loc *time.Location, now time.Time) []dayGroup {
	today := dateKey(now)
	tomorrow := dateKey(now.AddDate(0, 0, 1))

	var days []dayGroup
	var cur *dayGroup
	var curKey string
	for i, row := range rows {
		local := displayDay(row, loc)
		key := dateKey(local)
		if cur == nil || key != curKey {
			label := local.Format("Mon Jan 2")
			switch key {
			case today:
				label = "Today"
			case tomorrow:
				label = "Tomorrow"
			}
			days = append(days, dayGroup{Label: label, Today: key == today})
			cur = &days[len(days)-1]
			curKey = key
		}
		cur.Events = append(cur.Events, eventRow{
			Time:       eventTime(row, loc),
			Summary:    row.Summary,
			Owner:      row.Owner,
			OwnerClass: ownerClass(row.Owner),
			Calendar:   row.CalendarName,
			Tags:       row.Tags,
			Tentative:  row.Status == "tentative",
			Conflict:   conflict[i],
		})
		if conflict[i] {
			cur.Conflicts++
		}
	}
	return days
}

// displayDay returns the day row is shown under, as midnight in loc. An all-day
// row keeps its stored calendar date: converting that midnight-UTC value into a
// zone west of UTC would land it on the previous day (invariant 5).
func displayDay(row store.OccurrenceRow, loc *time.Location) time.Time {
	if row.AllDay {
		y, m, d := row.Start.UTC().Date()
		return time.Date(y, m, d, 0, 0, 0, 0, loc)
	}
	y, m, d := row.Start.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// sortForDisplay orders rows by display day, all-day rows first within a day,
// then by start. The store's start_utc order is not enough: it puts a bare date
// ahead of every instant on the same UTC date, which in a non-UTC zone splits a
// local day into several groups. Timed rows stay in start order, which
// markConflicts relies on.
func sortForDisplay(rows []store.OccurrenceRow, loc *time.Location) {
	sort.SliceStable(rows, func(i, j int) bool {
		di, dj := displayDay(rows[i], loc), displayDay(rows[j], loc)
		if !di.Equal(dj) {
			return di.Before(dj)
		}
		if rows[i].AllDay != rows[j].AllDay {
			return rows[i].AllDay
		}
		return rows[i].Start.Before(rows[j].Start)
	})
}

// markConflicts returns the indices of timed occurrences that overlap at least
// one other. Timed rows must be in start order. All-day events do not participate.
func markConflicts(rows []store.OccurrenceRow) map[int]bool {
	conflict := make(map[int]bool)
	var active []int // indices whose End is still ahead of the current start
	for i, r := range rows {
		if r.AllDay || !r.End.After(r.Start) {
			continue
		}
		kept := active[:0]
		for _, j := range active {
			if rows[j].End.After(r.Start) {
				kept = append(kept, j)
			}
		}
		active = kept
		if len(active) > 0 {
			conflict[i] = true
			for _, j := range active {
				conflict[j] = true
			}
		}
		active = append(active, i)
	}
	return conflict
}

func eventTime(row store.OccurrenceRow, loc *time.Location) string {
	if row.AllDay {
		return "all day"
	}
	return row.Start.In(loc).Format("15:04")
}

func dateKey(t time.Time) string { return t.Format("2006-01-02") }

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}

// ownerClass maps an owner name to a stable CSS palette class.
func ownerClass(owner string) string {
	if owner == "" {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(owner))
	return fmt.Sprintf("owner-%d", h.Sum32()%8)
}

func parsePositiveInt(s string) (int, error) {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not a number")
		}
		n = n*10 + int(r-'0')
		if n > 1_000_000 {
			return 0, fmt.Errorf("too large")
		}
	}
	if n == 0 {
		return 0, fmt.Errorf("zero")
	}
	return n, nil
}
