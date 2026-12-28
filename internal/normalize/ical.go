package normalize

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	ical "github.com/emersion/go-ical"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
)

const (
	icalDate     = "20060102"
	icalDateTime = "20060102T150405"
	icalUTC      = "20060102T150405Z"
)

// ICal normalizes one CalDAV calendar object resource. RFC 4791 puts a
// recurring master and all its overrides in one resource, so it returns one
// event per VEVENT, all with raw.RemoteID (the resource href). Any VEVENT that
// cannot be normalized fails the whole resource: the syncer then keeps every
// stored part of it rather than pruning the part it could not read.
//
// Each event keeps the whole resource as Raw. The resource is the unit the
// server versions (one ETag), and re-encoding a single VEVENT would fail on
// the strict encoder for objects iCloud itself accepted.
func ICal(raw provider.RawEvent, cal model.Calendar) ([]model.Event, error) {
	ic, err := decodeICal(raw.Body)
	if err != nil {
		return nil, fmt.Errorf("normalize ical: decoding %s: %w", raw.RemoteID, err)
	}
	if raw.RemoteID == "" {
		return nil, fmt.Errorf("normalize ical: resource has no href")
	}

	zones := zoneTable(ic.Children)
	var out []model.Event
	seen := make(map[[2]string]struct{})
	for _, comp := range ic.Children {
		if comp.Name != ical.CompEvent {
			continue // VTIMEZONE, and VTODO in a mixed collection
		}
		ev, err := icalEvent(comp, zones, raw, cal)
		if err != nil {
			return nil, fmt.Errorf("normalize ical %s: %w", raw.RemoteID, err)
		}
		key := [2]string{ev.UID, ev.RecurrenceID}
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("normalize ical %s: duplicate VEVENT for uid %q recurrence-id %q", raw.RemoteID, ev.UID, ev.RecurrenceID)
		}
		seen[key] = struct{}{}
		out = append(out, ev)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("normalize ical %s: resource has no VEVENT", raw.RemoteID)
	}
	return out, nil
}

// decodeICal parses an iCalendar object. go-ical panics on some malformed
// parameter lines instead of returning an error, and one bad event must not
// take down its calendar's sync goroutine.
func decodeICal(body []byte) (cal *ical.Calendar, err error) {
	defer func() {
		if r := recover(); r != nil {
			cal, err = nil, fmt.Errorf("malformed iCalendar: %v", r)
		}
	}()
	return ical.NewDecoder(bytes.NewReader(body)).Decode()
}

func icalEvent(comp *ical.Component, zones map[string]zone, raw provider.RawEvent, cal model.Calendar) (model.Event, error) {
	uid := propText(comp, ical.PropUID)
	if uid == "" {
		return model.Event{}, fmt.Errorf("VEVENT has no UID")
	}
	ev := model.Event{
		CalendarID: cal.ID,
		RemoteID:   raw.RemoteID,
		UID:        uid,
		Summary:    propText(comp, ical.PropSummary),
		Location:   propText(comp, ical.PropLocation),
		Status:     icalStatus(propText(comp, ical.PropStatus)),
		ETag:       raw.ETag,
		Raw:        raw.Body,
	}
	for _, name := range []string{ical.PropLastModified, ical.PropDateTimeStamp} {
		if p := comp.Props.Get(name); p != nil {
			if t, err := time.Parse(icalUTC, p.Value); err == nil {
				ev.UpdatedAt = t
				break
			}
		}
	}
	for _, p := range comp.Props.Values(ical.PropCategories) {
		names, err := p.TextList()
		if err != nil {
			continue // a label is decoration; a bad one must not drop the event
		}
		for _, n := range names {
			ev.SourceTags = addTag(ev.SourceTags, n)
		}
	}

	if err := icalTimes(&ev, comp, zones); err != nil {
		return model.Event{}, err
	}

	if p := comp.Props.Get(ical.PropRecurrenceID); p != nil {
		t, allDay, _, err := icalTime(p, zones)
		if err != nil {
			return model.Event{}, fmt.Errorf("RECURRENCE-ID: %w", err)
		}
		if allDay {
			ev.RecurrenceID = t.Format(dateLayout)
		} else {
			ev.RecurrenceID = t.UTC().Format(time.RFC3339)
		}
	} else {
		// An override never carries its own RRULE or EXDATE.
		if p := comp.Props.Get(ical.PropRecurrenceRule); p != nil {
			ev.RRULE = strings.TrimPrefix(p.Value, "RRULE:")
		}
		for _, p := range comp.Props.Values(ical.PropExceptionDates) {
			line, err := icalEXDATE(p, zones)
			if err != nil {
				return model.Event{}, fmt.Errorf("EXDATE: %w", err)
			}
			ev.EXDates = append(ev.EXDates, line)
		}
	}

	if cal.Redact {
		redact(&ev)
	}
	return ev, nil
}

// icalTimes fills Start, End, AllDay, and TZID from DTSTART and DTEND or
// DURATION. With neither, RFC 5545 makes an all-day event one day long and a
// timed event zero length.
func icalTimes(ev *model.Event, comp *ical.Component, zones map[string]zone) error {
	sp := comp.Props.Get(ical.PropDateTimeStart)
	if sp == nil {
		return fmt.Errorf("VEVENT has no DTSTART")
	}
	start, allDay, tzid, err := icalTime(sp, zones)
	if err != nil {
		return fmt.Errorf("DTSTART: %w", err)
	}
	ev.Start, ev.AllDay, ev.TZID = start, allDay, tzid

	switch ep, dp := comp.Props.Get(ical.PropDateTimeEnd), comp.Props.Get(ical.PropDuration); {
	case ep != nil:
		end, _, _, err := icalTime(ep, zones)
		if err != nil {
			return fmt.Errorf("DTEND: %w", err)
		}
		if allDay {
			// A date end is exclusive; keep it a date even if the producer
			// wrote a date-time.
			end = time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, time.UTC)
		}
		ev.End = end
	case dp != nil:
		d, err := dp.Duration()
		if err != nil {
			return fmt.Errorf("DURATION: %w", err)
		}
		if allDay {
			// Day-based durations stay on calendar dates.
			ev.End = start.AddDate(0, 0, int(d/(24*time.Hour)))
		} else {
			ev.End = start.Add(d)
		}
	case allDay:
		ev.End = start.AddDate(0, 0, 1)
	default:
		ev.End = start
	}
	if ev.End.Before(ev.Start) {
		ev.End = ev.Start
	}
	return nil
}

// icalTime parses a DATE or DATE-TIME property. A date is returned at UTC
// midnight with allDay set, the store's floating-date convention. A UTC value
// gets tzid "UTC". A TZID value is re-expressed in its resolved zone so the
// expander re-derives the offset per instance. A floating time has no zone to
// honor and is read as UTC with an empty tzid.
func icalTime(p *ical.Prop, zones map[string]zone) (t time.Time, allDay bool, tzid string, err error) {
	v := strings.TrimSpace(p.Value)
	if strings.EqualFold(p.Params.Get(ical.ParamValue), string(ical.ValueDate)) || len(v) == len(icalDate) {
		t, err = time.ParseInLocation(icalDate, v, time.UTC)
		return t, true, "", err
	}
	if strings.HasSuffix(v, "Z") {
		t, err = time.ParseInLocation(icalUTC, v, time.UTC)
		return t, false, "UTC", err
	}
	if name := p.Params.Get(ical.PropTimezoneID); name != "" {
		z, err := resolveZone(name, zones)
		if err != nil {
			return time.Time{}, false, "", err
		}
		t, err = time.ParseInLocation(icalDateTime, v, z.loc)
		return t, false, z.name, err
	}
	t, err = time.ParseInLocation(icalDateTime, v, time.UTC)
	return t, false, "", err
}

// icalEXDATE rewrites an EXDATE property as a line the expander can read
// without the resource's VTIMEZONEs: timed values become UTC instants, dates
// stay dates.
func icalEXDATE(p ical.Prop, zones map[string]zone) (string, error) {
	var vals []string
	allDay := false
	for _, v := range strings.Split(p.Value, ",") {
		one := ical.Prop{Name: p.Name, Params: p.Params, Value: v}
		t, isDate, _, err := icalTime(&one, zones)
		if err != nil {
			return "", err
		}
		if isDate {
			allDay = true
			vals = append(vals, t.Format(icalDate))
		} else {
			vals = append(vals, t.UTC().Format(icalUTC))
		}
	}
	if allDay {
		return "EXDATE;VALUE=DATE:" + strings.Join(vals, ","), nil
	}
	return "EXDATE:" + strings.Join(vals, ","), nil
}

func icalStatus(s string) string {
	switch strings.ToUpper(s) {
	case "CANCELLED":
		return model.StatusCancelled
	case "TENTATIVE":
		return model.StatusTentative
	default:
		return model.StatusConfirmed
	}
}

// propText returns a property's unescaped text, or "" when it is absent or
// malformed.
func propText(comp *ical.Component, name string) string {
	p := comp.Props.Get(name)
	if p == nil {
		return ""
	}
	s, err := p.Text()
	if err != nil {
		return p.Value
	}
	return s
}

// zone is a resolved TZID: the location to read wall times in, and the name to
// store as the event's tzid (empty when only a fixed offset could be found, so
// nothing downstream tries to load it).
type zone struct {
	loc  *time.Location
	name string
}

// vtimezone holds what resolveZone needs from a VTIMEZONE definition.
type vtimezone struct {
	licLocation string
	stdOffset   string
}

func zoneTable(children []*ical.Component) map[string]zone {
	defs := make(map[string]vtimezone)
	for _, c := range children {
		if c.Name != ical.CompTimezone {
			continue
		}
		id := propText(c, ical.PropTimezoneID)
		if id == "" {
			continue
		}
		var d vtimezone
		if p := c.Props.Get("X-LIC-LOCATION"); p != nil {
			d.licLocation = strings.TrimSpace(p.Value)
		}
		for _, sub := range c.Children {
			if sub.Name == ical.CompTimezoneStandard {
				if p := sub.Props.Get(ical.PropTimezoneOffsetTo); p != nil {
					d.stdOffset = p.Value
				}
			}
		}
		defs[id] = d
	}
	table := make(map[string]zone, len(defs))
	for id, d := range defs {
		if z, ok := zoneFromDef(id, d); ok {
			table[id] = z
		}
	}
	return table
}

// resolveZone maps a TZID to a zone. iCloud and other producers send TZIDs
// that are not IANA names, and VTIMEZONE bodies that do not match the real
// rules, so the IANA database is preferred to the definition: the TZID itself,
// then the VTIMEZONE's X-LIC-LOCATION, then a trailing Area/City in a
// path-style TZID. Only when no IANA name is found does it fall back to the
// definition's standard offset, which loses DST.
func resolveZone(tzid string, zones map[string]zone) (zone, error) {
	if z, ok := zones[tzid]; ok {
		return z, nil
	}
	if z, ok := zoneFromDef(tzid, vtimezone{}); ok {
		return z, nil
	}
	return zone{}, fmt.Errorf("unknown time zone %q", tzid)
}

func zoneFromDef(tzid string, d vtimezone) (zone, bool) {
	for _, name := range ianaCandidates(tzid, d.licLocation) {
		if loc, err := time.LoadLocation(name); err == nil {
			return zone{loc: loc, name: name}, true
		}
	}
	if off, ok := parseUTCOffset(d.stdOffset); ok {
		return zone{loc: time.FixedZone(tzid, off)}, true
	}
	return zone{}, false
}

func ianaCandidates(tzid, licLocation string) []string {
	var out []string
	add := func(s string) {
		s = strings.Trim(strings.TrimSpace(s), `"`)
		// "Local" and "" would load the server's own zone, which is never
		// what the producer meant.
		if s != "" && s != "Local" {
			out = append(out, s)
		}
	}
	add(tzid)
	add(licLocation)
	parts := strings.Split(strings.Trim(tzid, "/"), "/")
	for n := 3; n >= 2; n-- {
		if len(parts) > n {
			add(strings.Join(parts[len(parts)-n:], "/"))
		}
	}
	return out
}

// parseUTCOffset reads a TZOFFSETTO value such as "-0500" or "+053000".
func parseUTCOffset(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if len(s) != 5 && len(s) != 7 {
		return 0, false
	}
	sign := 1
	switch s[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, false
	}
	var h, m, sec int
	if _, err := fmt.Sscanf(s[1:5], "%02d%02d", &h, &m); err != nil {
		return 0, false
	}
	if len(s) == 7 {
		if _, err := fmt.Sscanf(s[5:7], "%02d", &sec); err != nil {
			return 0, false
		}
	}
	return sign * (h*3600 + m*60 + sec), true
}
