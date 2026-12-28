package normalize

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
)

func icalRaw(body string) provider.RawEvent {
	body = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//Test//EN\r\n" +
		strings.ReplaceAll(strings.TrimSpace(body), "\n", "\r\n") + "\r\nEND:VCALENDAR\r\n"
	return provider.RawEvent{RemoteID: "/1/calendars/home/a.ics", ETag: `"etag1"`, Body: []byte(body)}
}

func mustICal(t *testing.T, raw provider.RawEvent, cal model.Calendar) []model.Event {
	t.Helper()
	evs, err := ICal(raw, cal)
	if err != nil {
		t.Fatalf("ICal: %v", err)
	}
	return evs
}

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestICalSeriesWithOverrideAndEXDATE(t *testing.T) {
	evs := mustICal(t, icalRaw(`
BEGIN:VTIMEZONE
TZID:America/Los_Angeles
END:VTIMEZONE
BEGIN:VEVENT
UID:standup@example.com
DTSTAMP:20260901T000000Z
LAST-MODIFIED:20260902T030405Z
DTSTART;TZID=America/Los_Angeles:20260907T100000
DTEND;TZID=America/Los_Angeles:20260907T103000
RRULE:FREQ=WEEKLY;BYDAY=MO
EXDATE;TZID=America/Los_Angeles:20260921T100000,20260928T100000
SUMMARY:Standup
LOCATION:Kitchen
CATEGORIES:Work Stuff,Family
END:VEVENT
BEGIN:VEVENT
UID:standup@example.com
DTSTAMP:20260901T000000Z
RECURRENCE-ID;TZID=America/Los_Angeles:20260914T100000
DTSTART;TZID=America/Los_Angeles:20260915T100000
DTEND;TZID=America/Los_Angeles:20260915T103000
SUMMARY:Standup (moved)
END:VEVENT
`), plainCal)
	if len(evs) != 2 {
		t.Fatalf("got %d events, want master and override", len(evs))
	}
	la := mustLoad(t, "America/Los_Angeles")

	m := evs[0]
	if m.RemoteID != "/1/calendars/home/a.ics" || m.UID != "standup@example.com" || m.RecurrenceID != "" {
		t.Errorf("master identity = %q %q %q", m.RemoteID, m.UID, m.RecurrenceID)
	}
	if !m.Start.Equal(time.Date(2026, 9, 7, 10, 0, 0, 0, la)) || m.Start.Location().String() != "America/Los_Angeles" {
		t.Errorf("master start = %s", m.Start)
	}
	if m.TZID != "America/Los_Angeles" || m.AllDay {
		t.Errorf("master tzid = %q allDay = %v", m.TZID, m.AllDay)
	}
	if m.End.Sub(m.Start) != 30*time.Minute {
		t.Errorf("master length = %s", m.End.Sub(m.Start))
	}
	if m.RRULE != "FREQ=WEEKLY;BYDAY=MO" {
		t.Errorf("RRULE = %q", m.RRULE)
	}
	if want := []string{"EXDATE:20260921T170000Z,20260928T170000Z"}; !slices.Equal(m.EXDates, want) {
		t.Errorf("EXDates = %q, want %q", m.EXDates, want)
	}
	if m.Summary != "Standup" || m.Location != "Kitchen" || m.Status != model.StatusConfirmed || m.ETag != `"etag1"` {
		t.Errorf("master fields = %q %q %q %q", m.Summary, m.Location, m.Status, m.ETag)
	}
	if want := []string{"work-stuff", "family"}; !slices.Equal(m.SourceTags, want) {
		t.Errorf("tags = %q, want %q", m.SourceTags, want)
	}
	if !m.UpdatedAt.Equal(time.Date(2026, 9, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("updated = %s, want LAST-MODIFIED", m.UpdatedAt)
	}
	if len(m.Raw) == 0 {
		t.Error("master Raw is empty")
	}

	o := evs[1]
	if o.RecurrenceID != "2026-09-14T17:00:00Z" {
		t.Errorf("override RecurrenceID = %q, want the original start in UTC", o.RecurrenceID)
	}
	if o.RRULE != "" || o.EXDates != nil {
		t.Errorf("override carries recurrence: %q %q", o.RRULE, o.EXDates)
	}
	if !o.Start.Equal(time.Date(2026, 9, 15, 10, 0, 0, 0, la)) || o.Summary != "Standup (moved)" {
		t.Errorf("override = %s %q", o.Start, o.Summary)
	}
	if o.RemoteID != m.RemoteID {
		t.Errorf("override remote id %q differs from master %q", o.RemoteID, m.RemoteID)
	}
}

func TestICalAllDay(t *testing.T) {
	evs := mustICal(t, icalRaw(`
BEGIN:VEVENT
UID:bday@example.com
DTSTAMP:20260901T000000Z
DTSTART;VALUE=DATE:20260910
RRULE:FREQ=YEARLY
EXDATE;VALUE=DATE:20270910
SUMMARY:Birthday
END:VEVENT
BEGIN:VEVENT
UID:bday@example.com
DTSTAMP:20260901T000000Z
RECURRENCE-ID;VALUE=DATE:20280910
DTSTART;VALUE=DATE:20280911
DTEND;VALUE=DATE:20280913
SUMMARY:Birthday weekend
END:VEVENT
`), plainCal)
	m, o := evs[0], evs[1]
	if !m.AllDay || m.TZID != "" {
		t.Errorf("master allDay = %v tzid = %q", m.AllDay, m.TZID)
	}
	if !m.Start.Equal(time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)) || !m.End.Equal(time.Date(2026, 9, 11, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("master = %s to %s, want one floating day", m.Start, m.End)
	}
	if want := []string{"EXDATE;VALUE=DATE:20270910"}; !slices.Equal(m.EXDates, want) {
		t.Errorf("EXDates = %q, want %q", m.EXDates, want)
	}
	if o.RecurrenceID != "2028-09-10" {
		t.Errorf("override RecurrenceID = %q, want a date", o.RecurrenceID)
	}
	if !o.End.Equal(time.Date(2028, 9, 13, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("override end = %s, want exclusive date end", o.End)
	}
}

func TestICalTimeZones(t *testing.T) {
	cases := []struct {
		name     string
		tzid     string
		vtz      string
		wantTZID string
		// wantUTC is the instant 2026-09-10 09:00 local resolves to.
		wantUTC time.Time
	}{
		{
			name: "iana", tzid: "Europe/London",
			wantTZID: "Europe/London", wantUTC: time.Date(2026, 9, 10, 8, 0, 0, 0, time.UTC),
		},
		{
			name: "non-standard with X-LIC-LOCATION", tzid: "GMT Standard Time",
			vtz:      "X-LIC-LOCATION:Europe/London\nBEGIN:STANDARD\nDTSTART:19701025T020000\nTZOFFSETFROM:+0100\nTZOFFSETTO:+0000\nEND:STANDARD",
			wantTZID: "Europe/London", wantUTC: time.Date(2026, 9, 10, 8, 0, 0, 0, time.UTC),
		},
		{
			name: "path style", tzid: "/mozilla.org/20050126_1/America/New_York",
			wantTZID: "America/New_York", wantUTC: time.Date(2026, 9, 10, 13, 0, 0, 0, time.UTC),
		},
		{
			name: "three part path", tzid: "/example.com/zones/America/Argentina/Buenos_Aires",
			wantTZID: "America/Argentina/Buenos_Aires", wantUTC: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
		},
		{
			name: "offset only", tzid: "Custom Zone",
			vtz:      "BEGIN:STANDARD\nDTSTART:19701101T020000\nTZOFFSETFROM:-0400\nTZOFFSETTO:-0500\nEND:STANDARD",
			wantTZID: "", wantUTC: time.Date(2026, 9, 10, 14, 0, 0, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := ""
			if tc.vtz != "" {
				body = "BEGIN:VTIMEZONE\nTZID:" + tc.tzid + "\n" + tc.vtz + "\nEND:VTIMEZONE\n"
			}
			body += "BEGIN:VEVENT\nUID:z@example.com\nDTSTAMP:20260901T000000Z\n" +
				"DTSTART;TZID=\"" + tc.tzid + "\":20260910T090000\nSUMMARY:x\nEND:VEVENT"
			ev := mustICal(t, icalRaw(body), plainCal)[0]
			if ev.TZID != tc.wantTZID {
				t.Errorf("tzid = %q, want %q", ev.TZID, tc.wantTZID)
			}
			if !ev.Start.Equal(tc.wantUTC) {
				t.Errorf("start = %s, want %s", ev.Start.UTC(), tc.wantUTC)
			}
		})
	}
}

func TestICalUnknownZoneFails(t *testing.T) {
	_, err := ICal(icalRaw(`
BEGIN:VEVENT
UID:z@example.com
DTSTAMP:20260901T000000Z
DTSTART;TZID=Nowhere Standard Time:20260910T090000
END:VEVENT
`), plainCal)
	if err == nil || !strings.Contains(err.Error(), "unknown time zone") {
		t.Errorf("err = %v, want unknown time zone", err)
	}
}

func TestICalTimesAndStatus(t *testing.T) {
	cases := []struct {
		name       string
		props      string
		wantStart  time.Time
		wantLen    time.Duration
		wantTZID   string
		wantStatus string
	}{
		{
			name:      "utc with duration",
			props:     "DTSTART:20260910T160000Z\nDURATION:PT1H30M",
			wantStart: time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC), wantLen: 90 * time.Minute,
			wantTZID: "UTC", wantStatus: model.StatusConfirmed,
		},
		{
			name:      "no end is zero length",
			props:     "DTSTART:20260910T160000Z\nSTATUS:TENTATIVE",
			wantStart: time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC),
			wantTZID:  "UTC", wantStatus: model.StatusTentative,
		},
		{
			name:      "floating read as utc",
			props:     "DTSTART:20260910T160000\nDTEND:20260910T170000\nSTATUS:CANCELLED",
			wantStart: time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC), wantLen: time.Hour,
			wantTZID: "", wantStatus: model.StatusCancelled,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := mustICal(t, icalRaw("BEGIN:VEVENT\nUID:t@example.com\nDTSTAMP:20260901T000000Z\n"+tc.props+"\nEND:VEVENT"), plainCal)[0]
			if !ev.Start.Equal(tc.wantStart) || ev.End.Sub(ev.Start) != tc.wantLen {
				t.Errorf("times = %s + %s, want %s + %s", ev.Start, ev.End.Sub(ev.Start), tc.wantStart, tc.wantLen)
			}
			if ev.TZID != tc.wantTZID || ev.Status != tc.wantStatus {
				t.Errorf("tzid = %q status = %q, want %q %q", ev.TZID, ev.Status, tc.wantTZID, tc.wantStatus)
			}
		})
	}
}

func TestICalRedaction(t *testing.T) {
	ev := mustICal(t, icalRaw(`
BEGIN:VEVENT
UID:r@example.com
DTSTAMP:20260901T000000Z
DTSTART:20260910T160000Z
DTEND:20260910T170000Z
SUMMARY:1:1 with report: comp review
LOCATION:HR office
DESCRIPTION:notes
CATEGORIES:Blue
END:VEVENT
`), model.Calendar{ID: 9, Redact: true})[0]
	if ev.Summary != RedactedSummary || ev.Location != "" || ev.Raw != nil {
		t.Errorf("not redacted: summary=%q location=%q raw=%v", ev.Summary, ev.Location, ev.Raw != nil)
	}
	if ev.Start.IsZero() || !slices.Equal(ev.SourceTags, []string{"blue"}) {
		t.Errorf("redaction dropped time or label: %s %q", ev.Start, ev.SourceTags)
	}
}

func TestICalRejects(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"no uid", "BEGIN:VEVENT\nDTSTAMP:20260901T000000Z\nDTSTART:20260910T160000Z\nEND:VEVENT", "no UID"},
		{"no start", "BEGIN:VEVENT\nUID:a@example.com\nDTSTAMP:20260901T000000Z\nEND:VEVENT", "no DTSTART"},
		{"no vevent", "BEGIN:VTODO\nUID:a@example.com\nDTSTAMP:20260901T000000Z\nEND:VTODO", "no VEVENT"},
		{"duplicate", "BEGIN:VEVENT\nUID:a@example.com\nDTSTAMP:20260901T000000Z\nDTSTART:20260910T160000Z\nEND:VEVENT\n" +
			"BEGIN:VEVENT\nUID:a@example.com\nDTSTAMP:20260901T000000Z\nDTSTART:20260911T160000Z\nEND:VEVENT", "duplicate"},
		// go-ical panics on a character after a quoted parameter value.
		{"decoder panic", "BEGIN:VEVENT\nUID:a@example.com\nDTSTART;TZID=\"x\"y:20260910T160000\nEND:VEVENT", "malformed iCalendar"},
		{"bad date", "BEGIN:VEVENT\nUID:a@example.com\nDTSTART:2026-09-10\nEND:VEVENT", "DTSTART"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ICal(icalRaw(tc.body), plainCal)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
	if _, err := ICal(provider.RawEvent{Body: []byte("not ical")}, plainCal); err == nil {
		t.Error("garbage body: want error")
	}
}

func TestEventDispatchICloud(t *testing.T) {
	evs, err := Event(model.ProviderICloud, icalRaw("BEGIN:VEVENT\nUID:a@example.com\nDTSTAMP:20260901T000000Z\nDTSTART:20260910T160000Z\nEND:VEVENT"), plainCal)
	if err != nil || len(evs) != 1 || evs[0].UID != "a@example.com" {
		t.Errorf("dispatch = %+v, %v", evs, err)
	}
}
