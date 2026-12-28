package httpd

import (
	"database/sql"
	"io"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
)

// TestAllDayEventsLandOnTheirOwnDateWestOfUTC renders the web view in a zone
// west of UTC. An all-day event must appear under its own calendar date, never
// under the previous day (which is what formatting its midnight-UTC value in
// local time produces), and the next day's all-day event must not leak in.
func TestAllDayEventsLandOnTheirOwnDateWestOfUTC(t *testing.T) {
	st := testStore(t)
	ctx := t.Context()
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skipf("tzdata unavailable: %v", err)
	}

	acct, _ := st.UpsertAccount(ctx, model.Account{
		Person: "sam", Provider: model.ProviderGoogle,
		DisplayName: "K", CredentialRef: "k", Enabled: true,
	})
	cal, _ := st.UpsertCalendar(ctx, model.Calendar{AccountID: acct.ID, RemoteID: "f", DisplayName: "Family", Enabled: true})

	mk := func(uid, summary string, start, end time.Time, allDay bool) {
		t.Helper()
		err := st.WithTx(ctx, func(tx *sql.Tx) error {
			id, err := st.UpsertEvent(ctx, tx, model.Event{
				CalendarID: cal.ID, RemoteID: uid, UID: uid,
				AllDay: allDay, Start: start, End: end,
			})
			if err != nil {
				return err
			}
			return st.ReplaceOccurrences(ctx, tx, id, []model.Occurrence{{
				EventID: id, Owner: "sam", Summary: summary,
				AllDay: allDay, Start: start, End: end,
			}})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	day := func(d int) time.Time { return time.Date(2026, 9, d, 0, 0, 0, 0, time.UTC) }

	mk("a14", "ALLDAY-14", day(14), day(15), true)
	mk("a15", "ALLDAY-15", day(15), day(16), true)
	// 20:00 on the 14th in Los Angeles is 03:00Z on the 15th: same local day
	// as ALLDAY-14, a later UTC date.
	evening := time.Date(2026, 9, 14, 20, 0, 0, 0, la)
	mk("t14", "EVENING-14", evening, evening.Add(time.Hour), false)

	now := time.Date(2026, 9, 14, 10, 0, 0, 0, la)
	srv := New(Config{
		Store:     st,
		DisplayTZ: la,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       func() time.Time { return now },
	})

	tests := []struct {
		query string
		want  []string
	}{
		{"/view?layout=list&days=1", []string{"Today", "ALLDAY-14", "EVENING-14"}},
		{"/view?layout=list&days=2", []string{"Today", "ALLDAY-14", "EVENING-14", "Tomorrow", "ALLDAY-15"}},
	}
	marker := regexp.MustCompile(`Today|Tomorrow|(?:Sun|Mon|Tue) Sep \d+|ALLDAY-\d+|EVENING-\d+`)
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", tt.query, nil))
			got := marker.FindAllString(rec.Body.String(), -1)
			if !slices.Equal(got, tt.want) {
				t.Errorf("day headings and events = %q, want %q", got, tt.want)
			}
		})
	}
}
