package graph

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
)

const fixtureDir = "../../../testdata/fixtures/graph"

var testCal = model.Calendar{RemoteID: "cal1", DisplayName: "Calendar"}

// fakeGraph serves fixtures, rewriting the {{BASE}} placeholder in nextLink and
// deltaLink to its own URL.
func fakeGraph(t *testing.T, h func(w http.ResponseWriter, r *http.Request, serve func(string))) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	serve := func(w http.ResponseWriter) func(string) {
		return func(name string) {
			b, err := os.ReadFile(filepath.Join(fixtureDir, name))
			if err != nil {
				t.Fatalf("fixture %s: %v", name, err)
			}
			b = []byte(strings.ReplaceAll(string(b), "{{BASE}}", srv.URL))
			w.Header().Set("Content-Type", "application/json")
			w.Write(b)
		}
	}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h(w, r, serve(w))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newProvider(t *testing.T, srv *httptest.Server) *Provider {
	t.Helper()
	p := New(srv.Client(), 60*24*time.Hour, 400*24*time.Hour,
		WithEndpoint(srv.URL),
		WithClock(func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) }),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	p.minWait = time.Millisecond
	return p
}

func changedIDs(evs []provider.RawEvent) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.RemoteID
	}
	return out
}

func TestSyncFullPaginatesAndSkipsSeriesMaster(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		q := r.URL.Query()
		switch {
		case !strings.Contains(r.URL.Path, "calendarView/delta"):
			t.Fatalf("unexpected path %s", r.URL.Path)
		case q.Get("$skiptoken") == "SKIP2":
			serve("delta_page2.json")
		case q.Get("startDateTime") != "":
			if q.Get("endDateTime") == "" {
				t.Error("full delta missing endDateTime")
			}
			serve("delta_page1.json")
		default:
			t.Fatalf("unexpected query %s", r.URL.RawQuery)
		}
	})
	p := newProvider(t, srv)

	d, next, err := p.Sync(context.Background(), testCal, "")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if next != "DELTA1" {
		t.Errorf("next token = %q, want DELTA1", next)
	}
	if got := changedIDs(d.Changed); strings.Join(got, ",") != "EV1,EV2,EV3_OCC_20260921" {
		t.Errorf("changed = %v, want EV1, EV2, EV3 occurrence (seriesMaster dropped)", got)
	}
	if len(d.Deleted) != 0 || d.FullResync {
		t.Errorf("deleted=%v full=%v", d.Deleted, d.FullResync)
	}

	// The occurrence arrived with only its times; the master came after it.
	occ := bodyOf(t, d.Changed[2])
	if occ.Subject != "Weekly review" || occ.Location.DisplayName != "Room 4" || occ.ShowAs != "busy" {
		t.Errorf("occurrence not filled from its series: %+v", occ)
	}
	if len(occ.Categories) != 1 || occ.Categories[0] != "Planning" {
		t.Errorf("categories = %v, want [Planning]", occ.Categories)
	}
	if occ.Start.DateTime != "2026-09-21T17:00:00.0000000" {
		t.Errorf("start = %q, the occurrence's own time must win over the master's", occ.Start.DateTime)
	}
	if strings.Contains(string(d.Changed[2].Body), "Agenda notes") {
		t.Error("series body copied into the occurrence")
	}
}

type filledBody struct {
	ID       string `json:"id"`
	Subject  string `json:"subject"`
	IsAllDay *bool  `json:"isAllDay"`
	ShowAs   string `json:"showAs"`
	Location struct {
		DisplayName string `json:"displayName"`
	} `json:"location"`
	Categories []string `json:"categories"`
	Start      struct {
		DateTime string `json:"dateTime"`
	} `json:"start"`
}

func bodyOf(t *testing.T, e provider.RawEvent) filledBody {
	t.Helper()
	var b filledBody
	if err := json.Unmarshal(e.Body, &b); err != nil {
		t.Fatalf("decoding %s: %v", e.RemoteID, err)
	}
	return b
}

func TestSyncFillsAllDaySeriesAndKeepsExceptions(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		if !strings.Contains(r.URL.Path, "calendarView/delta") {
			t.Fatalf("unexpected request %s: the master is in the delta", r.URL.Path)
		}
		serve("delta_allday_series.json")
	})
	p := newProvider(t, srv)

	d, _, err := p.Sync(context.Background(), testCal, "")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if got := changedIDs(d.Changed); strings.Join(got, ",") != "AD_OCC_20261224,AD_EXC_20271224" {
		t.Fatalf("changed = %v", got)
	}
	occ := bodyOf(t, d.Changed[0])
	if occ.Subject != "Celebration" || occ.IsAllDay == nil || !*occ.IsAllDay {
		t.Errorf("all-day occurrence = %+v, want the series title and isAllDay", occ)
	}
	if exc := bodyOf(t, d.Changed[1]); exc.Subject != "Moved celebration" {
		t.Errorf("exception subject = %q, its own title must not be overwritten", exc.Subject)
	}
}

func TestSyncIncrementalRereadsEditedSeriesAndFetchesMissingMaster(t *testing.T) {
	var masterGets, instanceGets int
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		switch {
		case strings.Contains(r.URL.Path, "calendarView/delta"):
			serve("delta_series_incremental.json")
		case strings.HasSuffix(r.URL.Path, "/me/events/SERIES1/instances"):
			instanceGets++
			if r.URL.Query().Get("startDateTime") == "" || r.URL.Query().Get("endDateTime") == "" {
				t.Error("instances request missing its window")
			}
			serve("instances_series1.json")
		case strings.HasSuffix(r.URL.Path, "/me/events/SERIES9"):
			masterGets++
			serve("event_series9.json")
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("method %s: the provider is read-only", r.Method)
		}
	})
	p := newProvider(t, srv)

	d, next, err := p.Sync(context.Background(), testCal, "DELTA1")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if next != "DELTA2" || instanceGets != 1 || masterGets != 1 {
		t.Errorf("next=%q instanceGets=%d masterGets=%d", next, instanceGets, masterGets)
	}
	got := map[string]string{}
	for _, e := range d.Changed {
		got[e.RemoteID] = bodyOf(t, e).Subject
	}
	want := map[string]string{
		"S9_OCC_20260915":  "Swim practice",
		"EV3_OCC_20260914": "Weekly review (renamed)",
		"EV3_OCC_20260921": "Weekly review (renamed)",
	}
	if len(got) != len(want) || len(d.Changed) != len(want) {
		t.Fatalf("changed = %v, want %v", got, want)
	}
	for id, subj := range want {
		if got[id] != subj {
			t.Errorf("%s subject = %q, want %q", id, got[id], subj)
		}
	}
}

func TestSyncMissingMasterKeepsOccurrence(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		switch {
		case strings.Contains(r.URL.Path, "calendarView/delta"):
			serve("delta_series_incremental.json")
		case strings.HasSuffix(r.URL.Path, "/instances"):
			serve("instances_series1.json")
		default:
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":{"code":"ErrorItemNotFound"}}`))
		}
	})
	p := newProvider(t, srv)

	d, _, err := p.Sync(context.Background(), testCal, "DELTA1")
	if err != nil {
		t.Fatalf("Sync: %v, a deleted series must not fail the calendar", err)
	}
	if len(d.Changed) != 3 {
		t.Errorf("changed = %v", changedIDs(d.Changed))
	}
}

func TestSyncMasterFetchErrorFailsSync(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		switch {
		case strings.Contains(r.URL.Path, "calendarView/delta"):
			serve("delta_series_incremental.json")
		case strings.HasSuffix(r.URL.Path, "/instances"):
			serve("instances_series1.json")
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	p := newProvider(t, srv)

	if _, _, err := p.Sync(context.Background(), testCal, "DELTA1"); err == nil {
		t.Fatal("Sync succeeded; an untitled occurrence must not be stored with the token advanced")
	}
}

func TestSyncIncrementalRemovalAndCancellation(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		if r.URL.Query().Get("$deltatoken") != "DELTA1" {
			t.Errorf("deltatoken = %q, want DELTA1", r.URL.Query().Get("$deltatoken"))
		}
		serve("delta_incremental.json")
	})
	p := newProvider(t, srv)

	d, next, err := p.Sync(context.Background(), testCal, "DELTA1")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if next != "DELTA2" {
		t.Errorf("next = %q, want DELTA2", next)
	}
	if got := changedIDs(d.Changed); strings.Join(got, ",") != "EV1" {
		t.Errorf("changed = %v, want [EV1]", got)
	}
	if strings.Join(d.Deleted, ",") != "EV2,EV4" {
		t.Errorf("deleted = %v, want [EV2 (removed), EV4 (cancelled)]", d.Deleted)
	}
}

func TestSyncStaleTokenTriggersFullResync(t *testing.T) {
	var saw410, sawFull bool
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		q := r.URL.Query()
		switch {
		case q.Get("$deltatoken") == "STALE":
			saw410 = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusGone)
			b, _ := os.ReadFile(filepath.Join(fixtureDir, "delta_gone.json"))
			w.Write(b)
		case q.Get("$skiptoken") == "SKIP2":
			serve("delta_page2.json")
		case q.Get("startDateTime") != "":
			sawFull = true
			serve("delta_page1.json")
		default:
			t.Fatalf("unexpected query %s", r.URL.RawQuery)
		}
	})
	p := newProvider(t, srv)

	d, next, err := p.Sync(context.Background(), testCal, "STALE")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !saw410 || !sawFull {
		t.Fatalf("expected 410 then full resync (410=%v full=%v)", saw410, sawFull)
	}
	if !d.FullResync || next != "DELTA1" || len(d.Changed) != 3 {
		t.Errorf("resync: full=%v next=%q changed=%d", d.FullResync, next, len(d.Changed))
	}
}

func TestSyncRetriesOnThrottle(t *testing.T) {
	var calls int
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			w.Write([]byte(`{"error":{"code":"TooManyRequests"}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/instances") {
			serve("instances_series1.json")
			return
		}
		serve("delta_page2.json")
	})
	p := newProvider(t, srv)

	d, next, err := p.Sync(context.Background(), testCal, "DELTA1")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3 (one throttled, the delta, the series instances)", calls)
	}
	if next != "DELTA1" || len(d.Changed) != 2 {
		t.Errorf("after retry: next=%q changed=%d", next, len(d.Changed))
	}
}

func TestCalendars(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		if !strings.HasSuffix(r.URL.Path, "/me/calendars") {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		serve("calendars.json")
	})
	p := newProvider(t, srv)

	cals, err := p.Calendars(context.Background())
	if err != nil {
		t.Fatalf("Calendars: %v", err)
	}
	if len(cals) != 2 || cals[0].RemoteID != "cal1" || cals[1].DisplayName != "Team events" {
		t.Fatalf("calendars = %+v", cals)
	}
	if !cals[0].Enabled {
		t.Error("discovered calendar not enabled")
	}
}

func TestAccountEmail(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/me/calendar") {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		serve("calendar_default.json")
	})
	got, err := newProvider(t, srv).AccountEmail(context.Background())
	if err != nil || got != "sam@example.com" {
		t.Fatalf("AccountEmail = %q, %v; want the default calendar's owner", got, err)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	p := New(nil, 0, 0)
	p.minWait = time.Second
	p.maxWait = time.Minute

	if got := p.retryAfter("10"); got != 10*time.Second {
		t.Errorf(`retryAfter("10") = %v`, got)
	}
	if got := p.retryAfter("0"); got != time.Second {
		t.Errorf(`retryAfter("0") = %v, want clamped to minWait`, got)
	}
	if got := p.retryAfter("9999"); got != 9999*time.Second {
		t.Errorf(`retryAfter("9999") = %v, want 9999s (never shortened)`, got)
	}
	if got := p.retryAfter(""); got != 5*time.Second {
		t.Errorf(`retryAfter("") = %v, want 5*minWait`, got)
	}
	if got := p.retryAfter("garbage"); got != 5*time.Second {
		t.Errorf(`retryAfter("garbage") = %v`, got)
	}
}

func TestDeltaToken(t *testing.T) {
	if got := deltaToken("https://graph.microsoft.com/v1.0/me/calendarView/delta?$deltatoken=abc123"); got != "abc123" {
		t.Errorf("deltaToken = %q", got)
	}
	if got := deltaToken(""); got != "" {
		t.Errorf("deltaToken(empty) = %q", got)
	}
}

func TestSync401IsUnauthorized(t *testing.T) {
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken"}}`))
	})
	p := newProvider(t, srv)

	_, _, err := p.Sync(context.Background(), testCal, "DELTA1")
	if !errors.Is(err, provider.ErrUnauthorized) {
		t.Fatalf("Sync err = %v, want ErrUnauthorized", err)
	}
}

func TestSyncRevokedRefreshTokenIsUnauthorized(t *testing.T) {
	tokSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	t.Cleanup(tokSrv.Close)
	cfg := &oauth2.Config{Endpoint: oauth2.Endpoint{TokenURL: tokSrv.URL}}
	ctx := context.Background()
	client := oauth2.NewClient(ctx, cfg.TokenSource(ctx, &oauth2.Token{
		AccessToken: "old", RefreshToken: "revoked", Expiry: time.Now().Add(-time.Hour),
	}))

	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		t.Error("API reached despite failed token refresh")
	})
	p := New(client, time.Hour, time.Hour, WithEndpoint(srv.URL),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))

	_, _, err := p.Sync(ctx, testCal, "DELTA1")
	if !errors.Is(err, provider.ErrUnauthorized) {
		t.Fatalf("Sync err = %v, want ErrUnauthorized", err)
	}
}

func TestSyncLongRetryAfterReturnedToCaller(t *testing.T) {
	var calls int
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		calls++
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	p := newProvider(t, srv)

	start := time.Now()
	_, _, err := p.Sync(context.Background(), testCal, "DELTA1")
	var te *provider.ThrottledError
	if !errors.As(err, &te) {
		t.Fatalf("Sync err = %v, want ThrottledError", err)
	}
	if te.RetryAfter != 600*time.Second {
		t.Errorf("RetryAfter = %v, want the full 600s", te.RetryAfter)
	}
	if calls != 1 || time.Since(start) > time.Second {
		t.Errorf("calls=%d elapsed=%v: a wait past maxWait must not be slept inline", calls, time.Since(start))
	}
}

func TestSyncThrottledPastRetriesReturnsWait(t *testing.T) {
	var calls int
	srv := fakeGraph(t, func(w http.ResponseWriter, r *http.Request, serve func(string)) {
		calls++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	p := newProvider(t, srv)
	p.maxRetries = 2

	_, _, err := p.Sync(context.Background(), testCal, "DELTA1")
	var te *provider.ThrottledError
	if !errors.As(err, &te) {
		t.Fatalf("Sync err = %v, want ThrottledError", err)
	}
	if calls != 3 {
		t.Errorf("calls = %d, want 3 (first try plus 2 retries)", calls)
	}
}
