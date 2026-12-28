// Package caldav is the read-only CalDAV calendar provider, used for iCloud.
// It discovers calendars through the principal and calendar home (RFC 4791,
// RFC 5397), tracks changes with sync-collection (RFC 6578), and fetches
// event data with calendar-query and calendar-multiget. Plain net/http and
// encoding/xml: go-webdav's client has no sync-collection, fails a whole batch
// on one malformed object, and carries write methods this package must never
// reach. Every request passes a guard that refuses anything but PROPFIND and
// REPORT.
//
// Each calendar object resource becomes one RawEvent whose RemoteID is its
// href path and whose Body is the iCalendar data; normalize splits it into a
// master and its overrides.
package caldav

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
)

const (
	// DefaultEndpoint is iCloud's CalDAV service. It answers discovery and
	// points each account at its own partition host (pNN-caldav.icloud.com).
	DefaultEndpoint = "https://caldav.icloud.com"

	defaultCallTimeout = 60 * time.Second
	defaultMaxRetries  = 5
	defaultMinWait     = time.Second
	defaultMaxWait     = 2 * time.Minute
	defaultMaxBody     = 64 << 20
	// multigetBatch bounds the hrefs per calendar-multiget so one response
	// stays a reasonable size.
	multigetBatch = 100
	// maxSyncRounds bounds how many times a truncated sync-collection (507)
	// is continued in one Sync call.
	maxSyncRounds = 50
)

// Provider talks to one CalDAV account. Sync may be called for any calendar in
// that account. It is safe for concurrent use.
type Provider struct {
	http        *http.Client
	endpoint    *url.URL
	windowBack  time.Duration
	windowFwd   time.Duration
	callTimeout time.Duration
	maxRetries  int
	minWait     time.Duration
	maxWait     time.Duration
	maxBody     int64
	now         func() time.Time
	log         *slog.Logger
	username    string

	mu   sync.Mutex
	home *url.URL // calendar home, found on first use
}

// Option configures a Provider.
type Option func(*Provider)

// WithClock overrides the time source, for tests.
func WithClock(now func() time.Time) Option { return func(p *Provider) { p.now = now } }

// WithLogger sets the structured logger.
func WithLogger(l *slog.Logger) Option { return func(p *Provider) { p.log = l } }

// WithTransport sets the transport under the read-only guard, for tests.
func WithTransport(rt http.RoundTripper) Option {
	return func(p *Provider) { p.http.Transport.(*guard).base = rt }
}

// WithMinWait sets the shortest throttling back-off, for tests.
func WithMinWait(d time.Duration) Option { return func(p *Provider) { p.minWait = d } }

// New builds a provider for the account at endpoint (DefaultEndpoint for
// iCloud) with its username and app-specific password. windowBack and
// windowFwd bound a full sync around now. The password is held only in the
// transport and never appears in an error or log line.
func New(endpoint, username, password string, windowBack, windowFwd time.Duration, opts ...Option) (*Provider, error) {
	u, err := url.Parse(strings.TrimRight(endpoint, "/") + "/")
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("caldav: bad endpoint %q", endpoint)
	}
	if username == "" || password == "" {
		return nil, errors.New("caldav: username and password are required")
	}
	p := &Provider{
		http: &http.Client{
			Transport: newGuard(http.DefaultTransport, u, username, password),
			// Redirects are followed in do, keeping the method and body.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		endpoint:    u,
		windowBack:  windowBack,
		windowFwd:   windowFwd,
		callTimeout: defaultCallTimeout,
		maxRetries:  defaultMaxRetries,
		minWait:     defaultMinWait,
		maxWait:     defaultMaxWait,
		maxBody:     defaultMaxBody,
		now:         time.Now,
		log:         slog.Default(),
		username:    username,
	}
	for _, o := range opts {
		o(p)
	}
	return p, nil
}

// AccountEmail returns the username the server accepted. CalDAV has no
// reliable "who am I" email, and for iCloud the username is the Apple
// Account's email, so a completed discovery is the proof: it fails with
// provider.ErrUnauthorized on a wrong password.
func (p *Provider) AccountEmail(ctx context.Context) (string, error) {
	if _, err := p.calendarHome(ctx); err != nil {
		return "", err
	}
	return p.username, nil
}

// Calendars lists the account's event calendars. A collection that declares
// its components and leaves out VEVENT (an iCloud Reminders list) is skipped.
// RemoteID is the collection's path, so it survives the account moving to
// another partition host.
func (p *Provider) Calendars(ctx context.Context) ([]model.Calendar, error) {
	home, err := p.calendarHome(ctx)
	if err != nil {
		return nil, err
	}
	base, body, err := p.do(ctx, request{
		method: "PROPFIND", url: home.String(), depth: "1",
		body: `<?xml version="1.0" encoding="utf-8"?>` +
			`<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop>` +
			`<d:resourcetype/><d:displayname/><c:supported-calendar-component-set/>` +
			`</d:prop></d:propfind>`,
	})
	if err != nil {
		return nil, fmt.Errorf("caldav: listing calendars: %w", err)
	}
	ms, err := parseMultistatus(body)
	if err != nil {
		return nil, err
	}
	var out []model.Calendar
	for _, r := range ms.Responses {
		pr, ok := r.found()
		if !ok || pr.ResourceType == nil || pr.ResourceType.Calendar == nil {
			continue
		}
		if !holdsEvents(pr.SupportedComps) {
			continue
		}
		path, err := hrefPath(base, r.Href)
		if err != nil {
			continue
		}
		name := strings.TrimSpace(pr.DisplayName)
		if name == "" {
			name = path
		}
		out = append(out, model.Calendar{RemoteID: path, DisplayName: name, Enabled: true})
	}
	return out, nil
}

func holdsEvents(cs *compSet) bool {
	if cs == nil || len(cs.Comps) == 0 {
		return true // RFC 4791: absent means any component type
	}
	for _, c := range cs.Comps {
		if strings.EqualFold(c.Name, "VEVENT") {
			return true
		}
	}
	return false
}

// calendarHome finds the account's calendar home: current-user-principal at
// the endpoint, then calendar-home-set on the principal. iCloud answers both
// from the shared endpoint and names a partition host in the home URL.
func (p *Provider) calendarHome(ctx context.Context) (*url.URL, error) {
	p.mu.Lock()
	home := p.home
	p.mu.Unlock()
	if home != nil {
		return home, nil
	}

	principal, err := p.findHref(ctx, p.endpoint.String(),
		`<d:propfind xmlns:d="DAV:"><d:prop><d:current-user-principal/></d:prop></d:propfind>`,
		func(pr prop) *hrefProp { return pr.CurrentUserPrincipal })
	if err != nil {
		return nil, fmt.Errorf("caldav: finding principal: %w", err)
	}
	home, err = p.findHref(ctx, principal.String(),
		`<d:propfind xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:prop><c:calendar-home-set/></d:prop></d:propfind>`,
		func(pr prop) *hrefProp { return pr.CalendarHomeSet })
	if err != nil {
		return nil, fmt.Errorf("caldav: finding calendar home: %w", err)
	}
	if !strings.HasSuffix(home.Path, "/") {
		home.Path += "/"
	}

	p.mu.Lock()
	p.home = home
	p.mu.Unlock()
	return home, nil
}

// findHref PROPFINDs one href-valued property at depth 0 and resolves it
// against the URL that answered.
func (p *Provider) findHref(ctx context.Context, target, propfind string, pick func(prop) *hrefProp) (*url.URL, error) {
	base, body, err := p.do(ctx, request{
		method: "PROPFIND", url: target, depth: "0",
		body: `<?xml version="1.0" encoding="utf-8"?>` + propfind,
	})
	if err != nil {
		return nil, err
	}
	ms, err := parseMultistatus(body)
	if err != nil {
		return nil, err
	}
	for _, r := range ms.Responses {
		pr, ok := r.found()
		if !ok {
			continue
		}
		if h := pick(pr); h != nil && strings.TrimSpace(h.Href) != "" {
			return base.Parse(strings.TrimSpace(h.Href))
		}
	}
	return nil, errors.New("property not in response")
}

// collection resolves a calendar's stored path against the calendar home's
// host.
func (p *Provider) collection(ctx context.Context, cal model.Calendar) (*url.URL, error) {
	home, err := p.calendarHome(ctx)
	if err != nil {
		return nil, err
	}
	return home.Parse(cal.RemoteID)
}

// Sync returns changes to cal since token. An empty token means a full window
// sync. A token the server no longer accepts gets a full resync with
// Delta.FullResync set.
func (p *Provider) Sync(ctx context.Context, cal model.Calendar, token string) (provider.Delta, string, error) {
	log := p.log.With("calendar_id", cal.RemoteID)
	coll, err := p.collection(ctx, cal)
	if err != nil {
		return provider.Delta{}, "", err
	}

	if token != "" {
		d, next, err := p.delta(ctx, coll, token)
		if err == nil {
			log.Debug("caldav sync ok", "changed", len(d.Changed), "deleted", len(d.Deleted))
			return d, next, nil
		}
		if !errors.Is(err, errSyncTokenInvalid) {
			return provider.Delta{}, "", err
		}
		log.Info("caldav sync token invalid, doing full resync")
	}

	d, next, err := p.full(ctx, coll)
	if err != nil {
		return provider.Delta{}, "", err
	}
	d.FullResync = token != ""
	log.Debug("caldav full sync ok", "changed", len(d.Changed))
	return d, next, nil
}

// full fetches every resource with an instance in the window. The sync token
// is read first, so a change made during the query is reported again by the
// next delta rather than lost.
func (p *Provider) full(ctx context.Context, coll *url.URL) (provider.Delta, string, error) {
	token, err := p.currentToken(ctx, coll)
	if err != nil {
		return provider.Delta{}, "", err
	}

	now := p.now().UTC()
	start := now.Add(-p.windowBack).Format("20060102T150405Z")
	end := now.Add(p.windowFwd).Format("20060102T150405Z")
	base, body, err := p.do(ctx, request{
		method: "REPORT", url: coll.String(), depth: "1",
		body: `<?xml version="1.0" encoding="utf-8"?>` +
			`<c:calendar-query xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">` +
			`<d:prop><d:getetag/><c:calendar-data/></d:prop>` +
			`<c:filter><c:comp-filter name="VCALENDAR"><c:comp-filter name="VEVENT">` +
			`<c:time-range start="` + start + `" end="` + end + `"/>` +
			`</c:comp-filter></c:comp-filter></c:filter></c:calendar-query>`,
	})
	if err != nil {
		return provider.Delta{}, "", fmt.Errorf("caldav: calendar-query: %w", err)
	}
	ms, err := parseMultistatus(body)
	if err != nil {
		return provider.Delta{}, "", err
	}
	var d provider.Delta
	d.Changed, _ = p.objects(base, coll, ms)
	return d, token, nil
}

// currentToken reads the collection's DAV:sync-token (RFC 6578 section 4).
func (p *Provider) currentToken(ctx context.Context, coll *url.URL) (string, error) {
	_, body, err := p.do(ctx, request{
		method: "PROPFIND", url: coll.String(), depth: "0",
		body: `<?xml version="1.0" encoding="utf-8"?>` +
			`<d:propfind xmlns:d="DAV:"><d:prop><d:sync-token/></d:prop></d:propfind>`,
	})
	if err != nil {
		return "", fmt.Errorf("caldav: reading sync token: %w", err)
	}
	ms, err := parseMultistatus(body)
	if err != nil {
		return "", err
	}
	for _, r := range ms.Responses {
		if pr, ok := r.found(); ok && pr.SyncToken != "" {
			return strings.TrimSpace(pr.SyncToken), nil
		}
	}
	return "", errors.New("caldav: collection has no sync-token, sync-collection unsupported")
}

// delta runs sync-collection from token, then fetches the changed resources
// with calendar-multiget. A 507 on the collection itself means the server
// truncated the result; the report is repeated from the token it returned.
func (p *Provider) delta(ctx context.Context, coll *url.URL, token string) (provider.Delta, string, error) {
	changed := map[string]bool{}
	var order []string
	deleted := map[string]bool{}

	for round := 0; ; round++ {
		if round >= maxSyncRounds {
			return provider.Delta{}, "", fmt.Errorf("caldav: sync-collection still truncated after %d rounds", round)
		}
		base, body, err := p.do(ctx, request{
			method: "REPORT", url: coll.String(), depth: "0",
			body: `<?xml version="1.0" encoding="utf-8"?>` +
				`<d:sync-collection xmlns:d="DAV:">` +
				`<d:sync-token>` + xmlText(token) + `</d:sync-token>` +
				`<d:sync-level>1</d:sync-level><d:prop><d:getetag/></d:prop></d:sync-collection>`,
		})
		if err != nil {
			return provider.Delta{}, "", fmt.Errorf("caldav: sync-collection: %w", err)
		}
		ms, err := parseMultistatus(body)
		if err != nil {
			return provider.Delta{}, "", err
		}
		if ms.SyncToken == "" {
			return provider.Delta{}, "", errors.New("caldav: sync-collection returned no sync-token")
		}
		token = strings.TrimSpace(ms.SyncToken)

		truncated := false
		for _, r := range ms.Responses {
			path, err := hrefPath(base, r.Href)
			if err != nil {
				continue
			}
			if sameCollection(path, coll) {
				truncated = statusCode(r.Status) == http.StatusInsufficientStorage
				continue
			}
			if statusCode(r.Status) == http.StatusNotFound {
				deleted[path] = true
				delete(changed, path)
				continue
			}
			if _, ok := r.found(); ok {
				if !changed[path] {
					order = append(order, path)
				}
				changed[path] = true
				delete(deleted, path)
			}
		}
		if !truncated {
			break
		}
	}

	var d provider.Delta
	var hrefs []string
	for _, path := range order {
		if changed[path] {
			hrefs = append(hrefs, path)
		}
	}
	for i := 0; i < len(hrefs); i += multigetBatch {
		batch := hrefs[i:min(i+multigetBatch, len(hrefs))]
		evs, gone, err := p.multiget(ctx, coll, batch)
		if err != nil {
			return provider.Delta{}, "", err
		}
		d.Changed = append(d.Changed, evs...)
		for _, g := range gone {
			deleted[g] = true
		}
	}
	for path := range deleted {
		d.Deleted = append(d.Deleted, path)
	}
	return d, token, nil
}

// multiget fetches resources by href. One removed between the sync report and
// this call comes back 404 and is returned as gone.
func (p *Provider) multiget(ctx context.Context, coll *url.URL, hrefs []string) ([]provider.RawEvent, []string, error) {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` +
		`<c:calendar-multiget xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">` +
		`<d:prop><d:getetag/><c:calendar-data/></d:prop>`)
	for _, h := range hrefs {
		b.WriteString(`<d:href>` + xmlText(h) + `</d:href>`)
	}
	b.WriteString(`</c:calendar-multiget>`)

	base, body, err := p.do(ctx, request{method: "REPORT", url: coll.String(), depth: "1", body: b.String()})
	if err != nil {
		return nil, nil, fmt.Errorf("caldav: calendar-multiget: %w", err)
	}
	ms, err := parseMultistatus(body)
	if err != nil {
		return nil, nil, err
	}
	evs, gone := p.objects(base, coll, ms)
	return evs, gone, nil
}

// objects turns a calendar-query or calendar-multiget response into raw
// events. Resources with no VEVENT (tasks in a mixed collection) are left out;
// a 404 response is reported as gone.
func (p *Provider) objects(base, coll *url.URL, ms *multistatus) ([]provider.RawEvent, []string) {
	var evs []provider.RawEvent
	var gone []string
	for _, r := range ms.Responses {
		path, err := hrefPath(base, r.Href)
		if err != nil || sameCollection(path, coll) {
			continue
		}
		if statusCode(r.Status) == http.StatusNotFound {
			gone = append(gone, path)
			continue
		}
		pr, ok := r.found()
		if !ok || pr.CalendarData == "" {
			continue
		}
		data := []byte(pr.CalendarData)
		if !bytes.Contains(bytes.ToUpper(data), []byte("BEGIN:VEVENT")) {
			continue
		}
		evs = append(evs, provider.RawEvent{RemoteID: path, ETag: strings.TrimSpace(pr.ETag), Body: data})
	}
	return evs, gone
}

// hrefPath resolves an href against the URL that answered and returns its
// escaped path, the form used as RemoteID and sent back in multiget.
func hrefPath(base *url.URL, href string) (string, error) {
	u, err := base.Parse(strings.TrimSpace(href))
	if err != nil {
		return "", err
	}
	return u.EscapedPath(), nil
}

// sameCollection reports whether an href path names the collection itself,
// with or without its trailing slash.
func sameCollection(path string, coll *url.URL) bool {
	return strings.TrimSuffix(path, "/") == strings.TrimSuffix(coll.EscapedPath(), "/")
}
