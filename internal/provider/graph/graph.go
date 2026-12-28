// Package graph is the read-only Microsoft Graph calendar provider. It uses
// calendarView/delta, which expands recurrences server-side, so events reach
// the store as individual occurrences and the local expander is a no-op for
// them. The delta sends each occurrence with only its times; the provider
// fills in the series details from the master before returning it. Plain
// net/http, no SDK, GET only.
package graph

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
)

const (
	defaultBaseURL     = "https://graph.microsoft.com/v1.0"
	defaultCallTimeout = 30 * time.Second
	defaultMaxRetries  = 5
	defaultMinWait     = time.Second
	// defaultMaxWait is the longest Retry-After the provider sleeps through
	// inline. A longer one is handed to the caller as a ThrottledError rather
	// than holding a sync call open for minutes.
	defaultMaxWait = 2 * time.Minute
)

// errSyncTokenExpired is Graph's "the delta token is too old" (HTTP 410),
// which requires a full resync.
var errSyncTokenExpired = errors.New("graph: sync token expired")

// errNotFound is an HTTP 404, such as a series master deleted between the
// delta and the follow-up GET.
var errNotFound = errors.New("graph: not found")

// Provider talks to one Microsoft account. Sync may be called for any calendar
// in that account.
type Provider struct {
	http        *http.Client
	baseURL     string
	windowBack  time.Duration
	windowFwd   time.Duration
	callTimeout time.Duration
	maxRetries  int
	minWait     time.Duration
	maxWait     time.Duration
	now         func() time.Time
	log         *slog.Logger
}

// Option configures a Provider.
type Option func(*Provider)

// WithEndpoint overrides the Graph base URL (tests, or an on-LAN proxy).
func WithEndpoint(u string) Option {
	return func(p *Provider) { p.baseURL = strings.TrimRight(u, "/") }
}

// WithClock overrides the time source, for tests.
func WithClock(now func() time.Time) Option { return func(p *Provider) { p.now = now } }

// WithLogger sets the structured logger.
func WithLogger(l *slog.Logger) Option { return func(p *Provider) { p.log = l } }

// New builds a provider on an already-authenticated HTTP client.
func New(client *http.Client, windowBack, windowFwd time.Duration, opts ...Option) *Provider {
	p := &Provider{
		http:        client,
		baseURL:     defaultBaseURL,
		windowBack:  windowBack,
		windowFwd:   windowFwd,
		callTimeout: defaultCallTimeout,
		maxRetries:  defaultMaxRetries,
		minWait:     defaultMinWait,
		maxWait:     defaultMaxWait,
		now:         time.Now,
		log:         slog.Default(),
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Sync returns changes to cal since token. An empty token means a full window
// sync. On a 410 (dead delta token) it clears the token, does a full resync,
// and sets Delta.FullResync.
func (p *Provider) Sync(ctx context.Context, cal model.Calendar, token string) (provider.Delta, string, error) {
	log := p.log.With("calendar_id", cal.RemoteID)

	d, next, err := p.delta(ctx, cal, token)
	if err == nil {
		log.Debug("graph sync ok", "changed", len(d.Changed), "deleted", len(d.Deleted), "full", token == "")
		return d, next, nil
	}
	if token != "" && errors.Is(err, errSyncTokenExpired) {
		log.Info("graph delta token invalid, doing full resync")
		d, next, err = p.delta(ctx, cal, "")
		if err != nil {
			return provider.Delta{}, "", err
		}
		d.FullResync = true
		return d, next, nil
	}
	return provider.Delta{}, "", err
}

func (p *Provider) delta(ctx context.Context, cal model.Calendar, token string) (provider.Delta, string, error) {
	next := p.firstDeltaURL(cal.RemoteID, token)

	var d provider.Delta
	// Series masters carry the title, location, and all-day flag that
	// calendarView/delta leaves off each occurrence. They are kept for the
	// fill pass below and never stored themselves.
	masters := map[string]json.RawMessage{}
	var changedMasters []string
	var nextToken string
	for next != "" {
		page, err := p.get(ctx, next)
		if err != nil {
			return provider.Delta{}, "", err
		}
		for _, raw := range page.Value {
			var m itemMeta
			if err := json.Unmarshal(raw, &m); err != nil {
				return provider.Delta{}, "", fmt.Errorf("graph: decoding delta item: %w", err)
			}
			if m.ID == "" {
				continue
			}
			if m.Removed != nil || m.IsCancelled {
				d.Deleted = append(d.Deleted, m.ID)
				continue
			}
			if m.Type == "seriesMaster" {
				masters[m.ID] = append(json.RawMessage(nil), raw...)
				changedMasters = append(changedMasters, m.ID)
				continue
			}
			d.Changed = append(d.Changed, provider.RawEvent{
				RemoteID: m.ID,
				ETag:     m.ETag,
				Body:     append([]byte(nil), raw...),
			})
		}
		next = page.NextLink
		if next == "" {
			nextToken = deltaToken(page.DeltaLink)
		}
	}

	// An incremental delta can report an edited series with only its master,
	// so its occurrences are re-read. A full sync already holds every
	// occurrence in the window.
	if token != "" {
		for _, id := range changedMasters {
			insts, err := p.instances(ctx, id)
			if err != nil {
				return provider.Delta{}, "", err
			}
			d.Changed = append(d.Changed, insts...)
		}
		d.Changed = dedupeChanged(d.Changed)
	}

	if err := p.fillFromSeries(ctx, cal, d.Changed, masters); err != nil {
		return provider.Delta{}, "", err
	}
	return d, nextToken, nil
}

// seriesFields are the series-level properties an occurrence inherits from its
// master when calendarView/delta leaves them off. They are the ones normalize
// reads; the master's body and attendees are deliberately not copied.
var seriesFields = []string{
	"subject", "location", "categories", "isAllDay", "showAs",
	"sensitivity", "iCalUId", "lastModifiedDateTime",
}

// fillFromSeries completes each sparse occurrence (calendarView/delta sends
// only its id, times, and seriesMasterId) with its master's series fields. A
// master missing from this delta is fetched with a GET.
func (p *Provider) fillFromSeries(ctx context.Context, cal model.Calendar, evs []provider.RawEvent, masters map[string]json.RawMessage) error {
	for i := range evs {
		var occ map[string]json.RawMessage
		if err := json.Unmarshal(evs[i].Body, &occ); err != nil {
			return fmt.Errorf("graph: decoding occurrence %s: %w", evs[i].RemoteID, err)
		}
		var masterID string
		if raw, ok := occ["seriesMasterId"]; ok {
			_ = json.Unmarshal(raw, &masterID)
		}
		if _, hasSubject := occ["subject"]; masterID == "" || hasSubject {
			continue
		}

		master, ok := masters[masterID]
		if !ok {
			b, err := p.getRaw(ctx, fmt.Sprintf("%s/me/events/%s", p.baseURL, url.PathEscape(masterID)))
			if errors.Is(err, errNotFound) {
				// The series is gone; its occurrences arrive as removals in a
				// later delta. Storing this one untitled beats losing the sync.
				p.log.Warn("graph series master not found", "calendar_id", cal.RemoteID)
				masters[masterID] = nil
				continue
			}
			if err != nil {
				return err
			}
			master = b
			masters[masterID] = master
		}
		if master == nil {
			continue
		}

		var fields map[string]json.RawMessage
		if err := json.Unmarshal(master, &fields); err != nil {
			return fmt.Errorf("graph: decoding series master: %w", err)
		}
		for _, k := range seriesFields {
			if v, ok := fields[k]; ok {
				if _, own := occ[k]; !own {
					occ[k] = v
				}
			}
		}
		body, err := json.Marshal(occ)
		if err != nil {
			return fmt.Errorf("graph: encoding occurrence %s: %w", evs[i].RemoteID, err)
		}
		evs[i].Body = body
	}
	return nil
}

// instances lists a series' occurrences over the provider's window.
func (p *Provider) instances(ctx context.Context, masterID string) ([]provider.RawEvent, error) {
	start, end := p.window()
	q := url.Values{}
	q.Set("startDateTime", start)
	q.Set("endDateTime", end)
	next := fmt.Sprintf("%s/me/events/%s/instances?%s", p.baseURL, url.PathEscape(masterID), q.Encode())

	var out []provider.RawEvent
	for next != "" {
		page, err := p.get(ctx, next)
		if err != nil {
			return nil, err
		}
		for _, raw := range page.Value {
			var m itemMeta
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, fmt.Errorf("graph: decoding instance: %w", err)
			}
			if m.ID == "" || m.IsCancelled {
				continue
			}
			out = append(out, provider.RawEvent{RemoteID: m.ID, ETag: m.ETag, Body: append([]byte(nil), raw...)})
		}
		next = page.NextLink
	}
	return out, nil
}

// dedupeChanged keeps the last copy of each event id, in first-seen order, so
// a re-read instance replaces the delta's copy of the same occurrence.
func dedupeChanged(evs []provider.RawEvent) []provider.RawEvent {
	idx := make(map[string]int, len(evs))
	out := evs[:0:0]
	for _, e := range evs {
		if i, ok := idx[e.RemoteID]; ok {
			out[i] = e
			continue
		}
		idx[e.RemoteID] = len(out)
		out = append(out, e)
	}
	return out
}

func (p *Provider) window() (start, end string) {
	now := p.now().UTC()
	return now.Add(-p.windowBack).Format(time.RFC3339), now.Add(p.windowFwd).Format(time.RFC3339)
}

func (p *Provider) firstDeltaURL(calendarID, token string) string {
	base := fmt.Sprintf("%s/me/calendars/%s/calendarView/delta", p.baseURL, url.PathEscape(calendarID))
	q := url.Values{}
	if token == "" {
		start, end := p.window()
		q.Set("startDateTime", start)
		q.Set("endDateTime", end)
	} else {
		q.Set("$deltatoken", token)
	}
	return base + "?" + q.Encode()
}

// Calendars lists the account's calendars for the caller to persist.
func (p *Provider) Calendars(ctx context.Context) ([]model.Calendar, error) {
	next := p.baseURL + "/me/calendars"
	var out []model.Calendar
	for next != "" {
		var page struct {
			Value []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"value"`
			NextLink string `json:"@odata.nextLink"`
		}
		resp, err := p.getRaw(ctx, next)
		if err != nil {
			return nil, err
		}
		err = json.Unmarshal(resp, &page)
		if err != nil {
			return nil, fmt.Errorf("graph: decoding calendars: %w", err)
		}
		for _, c := range page.Value {
			out = append(out, model.Calendar{RemoteID: c.ID, DisplayName: c.Name, Enabled: true})
		}
		next = page.NextLink
	}
	return out, nil
}

// AccountEmail returns the signed-in account's address: the owner of its
// default calendar. Calendars.Read covers it, so no profile scope is needed.
func (p *Provider) AccountEmail(ctx context.Context) (string, error) {
	body, err := p.getRaw(ctx, p.baseURL+"/me/calendar?$select=owner")
	if err != nil {
		return "", err
	}
	var cal struct {
		Owner struct {
			Address string `json:"address"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(body, &cal); err != nil {
		return "", fmt.Errorf("graph: decoding default calendar: %w", err)
	}
	if cal.Owner.Address == "" {
		return "", fmt.Errorf("graph: default calendar has no owner address")
	}
	return cal.Owner.Address, nil
}

type deltaResponse struct {
	Value     []json.RawMessage `json:"value"`
	NextLink  string            `json:"@odata.nextLink"`
	DeltaLink string            `json:"@odata.deltaLink"`
}

type itemMeta struct {
	ID          string       `json:"id"`
	ETag        string       `json:"@odata.etag"`
	Type        string       `json:"type"`
	IsCancelled bool         `json:"isCancelled"`
	Removed     *removedInfo `json:"@removed"`
}

type removedInfo struct {
	Reason string `json:"reason"`
}

func (p *Provider) get(ctx context.Context, u string) (*deltaResponse, error) {
	body, err := p.getRaw(ctx, u)
	if err != nil {
		return nil, err
	}
	var dr deltaResponse
	if err := json.Unmarshal(body, &dr); err != nil {
		return nil, fmt.Errorf("graph: decoding delta page: %w", err)
	}
	return &dr, nil
}

// getRaw performs one GET with the Graph headers, retrying on throttling.
func (p *Provider) getRaw(ctx context.Context, u string) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		body, retry, wait, err := p.attempt(ctx, u)
		if err != nil {
			return nil, err
		}
		if !retry {
			return body, nil
		}
		// Retry-After is honored exactly: when it is too long to wait out here,
		// or retries are spent, the caller gets the full wait to respect.
		if wait > p.maxWait || attempt >= p.maxRetries {
			return nil, fmt.Errorf("graph: throttled after %d retries: %w", attempt, &provider.ThrottledError{RetryAfter: wait})
		}
		p.log.Warn("graph throttled, backing off", "wait", wait.String())
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (p *Provider) attempt(ctx context.Context, u string) (body []byte, retry bool, wait time.Duration, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, p.callTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, 0, fmt.Errorf("graph: building request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Prefer", `outlook.timezone="UTC", odata.maxpagesize=100`)

	resp, err := p.http.Do(req)
	if err != nil {
		return nil, false, 0, provider.ClassifyAuth(fmt.Errorf("graph: request failed: %w", err))
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, false, 0, fmt.Errorf("graph: reading body: %w", err)
		}
		return b, false, 0, nil

	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		return nil, true, p.retryAfter(resp.Header.Get("Retry-After")), nil

	case resp.StatusCode == http.StatusUnauthorized:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, false, 0, fmt.Errorf("graph: HTTP 401: %s: %w", strings.TrimSpace(string(snippet)), provider.ErrUnauthorized)

	case resp.StatusCode == http.StatusNotFound:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, false, 0, fmt.Errorf("graph: %s: %w", strings.TrimSpace(string(snippet)), errNotFound)

	case resp.StatusCode == http.StatusGone:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, false, 0, fmt.Errorf("graph: %s: %w", strings.TrimSpace(string(snippet)), errSyncTokenExpired)

	default:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, false, 0, fmt.Errorf("graph: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
}

// retryAfter parses a Retry-After header (delta seconds or HTTP date), with
// minWait as a floor. There is no ceiling: Graph's value is a minimum and
// waiting less violates it. A missing or unparseable value backs off by five
// times minWait.
func (p *Provider) retryAfter(h string) time.Duration {
	fallback := 5 * p.minWait
	h = strings.TrimSpace(h)
	if h == "" {
		return p.floorWait(fallback)
	}
	if secs, err := strconv.Atoi(h); err == nil {
		return p.floorWait(time.Duration(secs) * time.Second)
	}
	if t, err := http.ParseTime(h); err == nil {
		return p.floorWait(time.Until(t))
	}
	return p.floorWait(fallback)
}

func (p *Provider) floorWait(d time.Duration) time.Duration {
	return max(d, p.minWait)
}

// deltaToken extracts the $deltatoken value from an @odata.deltaLink URL.
func deltaToken(deltaLink string) string {
	if deltaLink == "" {
		return ""
	}
	u, err := url.Parse(deltaLink)
	if err != nil {
		return ""
	}
	return u.Query().Get("$deltatoken")
}
