package caldav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
)

const (
	fixtureDir   = "../../../testdata/fixtures/icloud"
	testUser     = "alex@example.com"
	testPassword = "abcd-efgh-ijkl-mnop"
	homePath     = "/1234567890/calendars/home/"
)

var testCal = model.Calendar{RemoteID: homePath, DisplayName: "Family"}

// call is one request a fake server saw.
type call struct {
	server, method, path, depth, body string
	user, pass                        string
	authed                            bool
}

// fakeICloud is a discovery endpoint plus a partition host, as iCloud has.
// Discovery on the endpoint names the partition host as the calendar home.
type fakeICloud struct {
	t        *testing.T
	endpoint *httptest.Server
	home     *httptest.Server
	mu       sync.Mutex
	calls    []call
	// report answers REPORTs and PROPFINDs on the partition host below the
	// home; nil fails the test.
	report func(w http.ResponseWriter, c call)
}

func newFake(t *testing.T) *fakeICloud {
	t.Helper()
	f := &fakeICloud{t: t}
	f.endpoint = httptest.NewServer(f.handler("endpoint", func(w http.ResponseWriter, c call) {
		switch {
		case c.method == "PROPFIND" && c.path == "/" && strings.Contains(c.body, "current-user-principal"):
			f.serve(w, "principal.xml")
		case c.method == "PROPFIND" && c.path == "/1234567890/principal/" && strings.Contains(c.body, "calendar-home-set"):
			f.serve(w, "homeset.xml")
		default:
			t.Errorf("endpoint: unexpected %s %s", c.method, c.path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	f.home = httptest.NewServer(f.handler("home", func(w http.ResponseWriter, c call) {
		if c.method == "PROPFIND" && c.path == "/1234567890/calendars/" && c.depth == "1" {
			f.serve(w, "calendars.xml")
			return
		}
		if f.report == nil {
			t.Errorf("home: unexpected %s %s", c.method, c.path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.report(w, c)
	}))
	t.Cleanup(f.endpoint.Close)
	t.Cleanup(f.home.Close)
	return f
}

func (f *fakeICloud) handler(name string, h func(http.ResponseWriter, call)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		user, pass, ok := r.BasicAuth()
		c := call{
			server: name, method: r.Method, path: r.URL.Path, depth: r.Header.Get("Depth"),
			body: string(b), user: user, pass: pass, authed: ok,
		}
		f.mu.Lock()
		f.calls = append(f.calls, c)
		f.mu.Unlock()
		h(w, c)
	})
}

func (f *fakeICloud) serve(w http.ResponseWriter, name string) {
	b, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		f.t.Fatalf("fixture %s: %v", name, err)
	}
	b = bytes.ReplaceAll(b, []byte("{{HOME}}"), []byte(f.home.URL))
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	w.Write(b)
}

func (f *fakeICloud) seen() []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeICloud) provider(t *testing.T, opts ...Option) *Provider {
	t.Helper()
	opts = append([]Option{
		WithClock(func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) }),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		WithMinWait(time.Millisecond),
	}, opts...)
	p, err := New(f.endpoint.URL, testUser, testPassword, 60*24*time.Hour, 400*24*time.Hour, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func remoteIDs(evs []provider.RawEvent) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.RemoteID
	}
	return out
}

func TestCalendarsDiscoversThroughPartitionHost(t *testing.T) {
	f := newFake(t)
	cals, err := f.provider(t).Calendars(context.Background())
	if err != nil {
		t.Fatalf("Calendars: %v", err)
	}
	want := []model.Calendar{
		{RemoteID: "/1234567890/calendars/home/", DisplayName: "Family", Enabled: true},
		{RemoteID: "/1234567890/calendars/A1B2C3D4-test/", DisplayName: "Concordia Test", Enabled: true},
	}
	if !slices.Equal(cals, want) {
		t.Errorf("calendars = %+v\nwant %+v (shared kept; no Reminders list, subscription, inbox, or home itself)", cals, want)
	}

	calls := f.seen()
	if len(calls) != 3 {
		t.Fatalf("got %d requests, want principal, home-set, listing: %+v", len(calls), calls)
	}
	for i, c := range calls {
		if c.user != testUser || c.pass != testPassword {
			t.Errorf("request %d to %s not authenticated as the account", i, c.server)
		}
		if c.method != "PROPFIND" {
			t.Errorf("request %d method = %s", i, c.method)
		}
	}
	if calls[2].server != "home" {
		t.Errorf("listing went to %s, want the partition host", calls[2].server)
	}
	if calls[0].depth != "0" || calls[1].depth != "0" || calls[2].depth != "1" {
		t.Errorf("depths = %q %q %q", calls[0].depth, calls[1].depth, calls[2].depth)
	}
}

func TestDiscoveryFollowsRedirectKeepingMethod(t *testing.T) {
	f := newFake(t)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, f.endpoint.URL+"/", http.StatusMovedPermanently)
	}))
	t.Cleanup(redirector.Close)

	p, err := New(redirector.URL, testUser, testPassword, time.Hour, time.Hour,
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Calendars(context.Background()); err != nil {
		t.Fatalf("Calendars through a 301: %v", err)
	}
	first := f.seen()[0]
	if first.method != "PROPFIND" || !strings.Contains(first.body, "current-user-principal") {
		t.Errorf("redirected request = %s with body %q, want the PROPFIND kept", first.method, first.body)
	}
}

func TestFullSyncReadsTokenFirstThenQueriesWindow(t *testing.T) {
	f := newFake(t)
	var order []string
	f.report = func(w http.ResponseWriter, c call) {
		if c.path != homePath {
			t.Errorf("request to %s, want the calendar", c.path)
		}
		switch {
		case c.method == "PROPFIND" && strings.Contains(c.body, "sync-token"):
			order = append(order, "token")
			if c.depth != "0" {
				t.Errorf("sync-token PROPFIND depth = %q", c.depth)
			}
			f.serve(w, "synctoken.xml")
		case c.method == "REPORT" && strings.Contains(c.body, "calendar-query"):
			order = append(order, "query")
			if !strings.Contains(c.body, `start="20260708T120000Z"`) || !strings.Contains(c.body, `end="20271011T120000Z"`) {
				t.Errorf("calendar-query time range wrong: %s", c.body)
			}
			if c.depth != "1" {
				t.Errorf("calendar-query depth = %q", c.depth)
			}
			f.serve(w, "query.xml")
		default:
			t.Errorf("unexpected %s %s", c.method, c.body)
		}
	}

	d, token, err := f.provider(t).Sync(context.Background(), testCal, "")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !slices.Equal(order, []string{"token", "query"}) {
		t.Errorf("order = %q, want the token read before the query", order)
	}
	if token != "HwoQEgwAAAAAAAAAAAAAAAAAGAAiCwiAgICAgICAgIAB" {
		t.Errorf("token = %q", token)
	}
	if d.FullResync {
		t.Error("an initial sync is not a resync")
	}
	want := []string{homePath + "standup.ics", homePath + "birthday.ics"}
	if got := remoteIDs(d.Changed); !slices.Equal(got, want) {
		t.Errorf("changed = %q, want %q (the VTODO left out)", got, want)
	}
	if d.Changed[0].ETag != `"mk2v1"` {
		t.Errorf("etag = %q", d.Changed[0].ETag)
	}
	if body := string(d.Changed[0].Body); !strings.Contains(body, "RECURRENCE-ID") || !strings.HasPrefix(body, "BEGIN:VCALENDAR") {
		t.Errorf("CDATA body not passed through whole: %q", body)
	}
	if body := string(d.Changed[1].Body); !strings.Contains(body, "Sam & Alex anniversary\r\n") {
		t.Errorf("escaped body not decoded: %q", body)
	}
}

func TestDeltaSyncCollectionThenMultiget(t *testing.T) {
	f := newFake(t)
	f.report = func(w http.ResponseWriter, c call) {
		switch {
		case strings.Contains(c.body, "sync-collection"):
			if !strings.Contains(c.body, "<d:sync-token>OLD&amp;TOKEN</d:sync-token>") {
				t.Errorf("token not sent escaped: %s", c.body)
			}
			if c.depth != "0" {
				t.Errorf("sync-collection depth = %q, RFC 6578 requires 0", c.depth)
			}
			f.serve(w, "sync_delta.xml")
		case strings.Contains(c.body, "calendar-multiget"):
			for _, h := range []string{"standup.ics", "new.ics"} {
				if !strings.Contains(c.body, "<d:href>"+homePath+h+"</d:href>") {
					t.Errorf("multiget missing %s: %s", h, c.body)
				}
			}
			if strings.Contains(c.body, "old.ics") {
				t.Error("multiget asked for a deleted resource")
			}
			f.serve(w, "multiget.xml")
		default:
			t.Errorf("unexpected %s %s", c.method, c.body)
		}
	}

	d, token, err := f.provider(t).Sync(context.Background(), testCal, "OLD&TOKEN")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if token != "HwoQEgwAAAAAAAAAAAAAAAAAGAAiCwiAgICAgICAgIAC" {
		t.Errorf("token = %q", token)
	}
	if got := remoteIDs(d.Changed); !slices.Equal(got, []string{homePath + "standup.ics"}) {
		t.Errorf("changed = %q", got)
	}
	slices.Sort(d.Deleted)
	// new.ics changed and was then removed before the multiget: gone too.
	if want := []string{homePath + "new.ics", homePath + "old.ics"}; !slices.Equal(d.Deleted, want) {
		t.Errorf("deleted = %q, want %q", d.Deleted, want)
	}
	if d.FullResync {
		t.Error("delta marked as resync")
	}
}

func TestDeltaContinuesTruncatedReport(t *testing.T) {
	f := newFake(t)
	var tokens []string
	f.report = func(w http.ResponseWriter, c call) {
		switch {
		case strings.Contains(c.body, "<d:sync-token>T1<"):
			tokens = append(tokens, "T1")
			f.serve(w, "sync_truncated.xml")
		case strings.Contains(c.body, "<d:sync-token>PARTIAL-1<"):
			tokens = append(tokens, "PARTIAL-1")
			f.serve(w, "sync_rest.xml")
		case strings.Contains(c.body, "calendar-multiget"):
			f.serve(w, "query.xml")
		default:
			t.Errorf("unexpected %s %s", c.method, c.body)
		}
	}
	d, token, err := f.provider(t).Sync(context.Background(), testCal, "T1")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !slices.Equal(tokens, []string{"T1", "PARTIAL-1"}) || token != "DONE-2" {
		t.Errorf("reports from %q ending at %q, want T1 then PARTIAL-1 ending at DONE-2", tokens, token)
	}
	if len(d.Changed) == 0 {
		t.Error("no changes fetched")
	}
}

func TestInvalidTokenDoesFullResync(t *testing.T) {
	f := newFake(t)
	f.report = func(w http.ResponseWriter, c call) {
		switch {
		case strings.Contains(c.body, "sync-collection"):
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			b, _ := os.ReadFile(filepath.Join(fixtureDir, "sync_invalid_token.xml"))
			w.Write(b)
		case c.method == "PROPFIND":
			f.serve(w, "synctoken.xml")
		case strings.Contains(c.body, "calendar-query"):
			f.serve(w, "query.xml")
		default:
			t.Errorf("unexpected %s %s", c.method, c.body)
		}
	}
	d, token, err := f.provider(t).Sync(context.Background(), testCal, "STALE")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !d.FullResync || len(d.Changed) != 2 || token == "STALE" {
		t.Errorf("resync = %v, changed %d, token %q", d.FullResync, len(d.Changed), token)
	}
}

func TestForbiddenWithoutTokenErrorIsNotAResync(t *testing.T) {
	f := newFake(t)
	f.report = func(w http.ResponseWriter, c call) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("<error xmlns=\"DAV:\"><need-privileges/></error>"))
	}
	_, _, err := f.provider(t).Sync(context.Background(), testCal, "TOKEN")
	if err == nil || errors.Is(err, errSyncTokenInvalid) {
		t.Errorf("err = %v, want a plain error", err)
	}
}

func TestUnauthorized(t *testing.T) {
	f := newFake(t)
	f.endpoint.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte("bad credentials for " + testUser))
	})
	_, err := f.provider(t).Calendars(context.Background())
	if !errors.Is(err, provider.ErrUnauthorized) {
		t.Errorf("err = %v, want ErrUnauthorized", err)
	}
	if strings.Contains(err.Error(), testPassword) {
		t.Error("error carries the password")
	}
}

func TestThrottling(t *testing.T) {
	t.Run("short wait is retried", func(t *testing.T) {
		f := newFake(t)
		var n atomic.Int32
		inner := f.endpoint.Config.Handler
		f.endpoint.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			inner.ServeHTTP(w, r)
		})
		if _, err := f.provider(t).Calendars(context.Background()); err != nil {
			t.Fatalf("Calendars after a 503: %v", err)
		}
	})
	t.Run("long wait goes to the caller exactly", func(t *testing.T) {
		f := newFake(t)
		f.endpoint.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "600")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		_, err := f.provider(t).Calendars(context.Background())
		var te *provider.ThrottledError
		if !errors.As(err, &te) || te.RetryAfter != 10*time.Minute {
			t.Errorf("err = %v, want ThrottledError of 10m", err)
		}
	})
}

// countingTransport records what reaches the network.
type countingTransport struct {
	n    atomic.Int32
	base http.RoundTripper
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.base.RoundTrip(r)
}

func TestGuardRefusesEveryWriteMethod(t *testing.T) {
	f := newFake(t)
	ct := &countingTransport{base: http.DefaultTransport}
	p := f.provider(t, WithTransport(ct))
	for _, m := range []string{"PUT", "DELETE", "PROPPATCH", "MKCALENDAR", "MKCOL", "POST", "PATCH", "MOVE", "COPY", "LOCK", "UNLOCK", "ACL", "GET", "OPTIONS"} {
		req, _ := http.NewRequest(m, f.home.URL+homePath+"x.ics", strings.NewReader("BEGIN:VCALENDAR"))
		resp, err := p.http.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, ErrMethodRefused) {
			t.Errorf("%s: err = %v, want ErrMethodRefused", m, err)
		}
	}
	if n := ct.n.Load(); n != 0 {
		t.Errorf("%d refused requests reached the network", n)
	}
	for _, c := range f.seen() {
		t.Errorf("server saw %s %s", c.method, c.path)
	}
}

func TestGuardRefusesForeignHomeHost(t *testing.T) {
	f := newFake(t)
	f.endpoint.Config.Handler = f.handler("endpoint", func(w http.ResponseWriter, c call) {
		if strings.Contains(c.body, "current-user-principal") {
			f.serve(w, "principal.xml")
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		w.Write([]byte(`<multistatus xmlns="DAV:"><response><href>/p/</href><propstat><prop>` +
			`<calendar-home-set xmlns="urn:ietf:params:xml:ns:caldav"><href xmlns="DAV:">http://calendars.example.net/1/</href></calendar-home-set>` +
			`</prop><status>HTTP/1.1 200 OK</status></propstat></response></multistatus>`))
	})
	ct := &countingTransport{base: http.DefaultTransport}
	_, err := f.provider(t, WithTransport(ct)).Calendars(context.Background())
	if !errors.Is(err, errHostRefused) {
		t.Errorf("err = %v, want the foreign host refused", err)
	}
	if n := ct.n.Load(); n != 2 {
		t.Errorf("%d requests reached the network, want only the two discovery calls", n)
	}
}

func TestGuardHostRules(t *testing.T) {
	ep, _ := url.Parse(DefaultEndpoint)
	g := newGuard(http.DefaultTransport, ep, "u", "p")
	cases := map[string]bool{
		"https://caldav.icloud.com/":           true,
		"https://p67-caldav.icloud.com:443/1/": true,
		"https://icloud.com/":                  true,
		"http://p67-caldav.icloud.com/":        false, // never downgrade
		"https://evil-icloud.com/":             false,
		"https://icloud.com.example.net/":      false,
		"https://example.com/":                 false,
	}
	for raw, want := range cases {
		u, _ := url.Parse(raw)
		if got := g.hostAllowed(u); got != want {
			t.Errorf("hostAllowed(%s) = %v, want %v", raw, got, want)
		}
	}

	local, _ := url.Parse("http://127.0.0.1:8443/")
	g = newGuard(http.DefaultTransport, local, "u", "p")
	for raw, want := range map[string]bool{"http://127.0.0.1:9000/": true, "http://0.0.1:1/": false} {
		u, _ := url.Parse(raw)
		if got := g.hostAllowed(u); got != want {
			t.Errorf("ip endpoint: hostAllowed(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestPasswordNeverLogged(t *testing.T) {
	f := newFake(t)
	var logs bytes.Buffer
	var n atomic.Int32
	inner := f.endpoint.Config.Handler
	f.endpoint.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		inner.ServeHTTP(w, r)
	})
	f.report = func(w http.ResponseWriter, c call) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("internal error"))
	}
	p := f.provider(t, WithLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	_, _, err := p.Sync(context.Background(), testCal, "TOKEN")
	if err == nil {
		t.Fatal("want an error from the 500")
	}
	if logs.Len() == 0 {
		t.Fatal("expected the throttle to log")
	}
	for _, s := range []string{logs.String(), err.Error()} {
		if strings.Contains(s, testPassword) {
			t.Errorf("password leaked: %s", s)
		}
	}
}

func TestNewRejectsBadInput(t *testing.T) {
	for _, tc := range []struct{ ep, user, pass string }{
		{"ftp://caldav.example.com", "u", "p"},
		{"https://", "u", "p"},
		{DefaultEndpoint, "", "p"},
		{DefaultEndpoint, "u", ""},
	} {
		if _, err := New(tc.ep, tc.user, tc.pass, time.Hour, time.Hour); err == nil {
			t.Errorf("New(%q, %q, ...) succeeded", tc.ep, tc.user)
		}
	}
}
