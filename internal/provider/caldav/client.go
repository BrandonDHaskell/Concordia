package caldav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bhaskell/Concordia/internal/provider"
)

// ErrMethodRefused is returned, before anything is sent, for any HTTP method
// that could change the remote calendar. Concordia is read-only against
// providers (invariant 1), and this is where that is enforced for CalDAV.
var ErrMethodRefused = errors.New("caldav: method refused, provider access is read-only")

// errHostRefused is returned, before anything is sent, for a request to a host
// the account's credentials do not belong to.
var errHostRefused = errors.New("caldav: host refused")

// errNotFound is an HTTP 404 on a collection.
var errNotFound = errors.New("caldav: not found")

// errSyncTokenInvalid is a sync-collection REPORT refused because the token is
// no longer valid (RFC 6578 DAV:valid-sync-token), which requires a full
// resync.
var errSyncTokenInvalid = errors.New("caldav: sync token invalid")

// allowedMethods is everything Concordia needs: discovery is PROPFIND, and
// calendar-query, calendar-multiget, and sync-collection are REPORTs.
var allowedMethods = map[string]bool{
	"PROPFIND": true,
	"REPORT":   true,
}

const maxRedirects = 5

// guard is the provider's only HTTP transport. It refuses every method but
// PROPFIND and REPORT, refuses hosts outside the endpoint's domain, and adds
// the account's Basic credentials to what remains. Credentials are added here,
// per request, rather than once on a client so that no request can leave with
// them for a host they do not belong to.
type guard struct {
	base     http.RoundTripper
	scheme   string
	host     string // endpoint hostname, no port
	parent   string // endpoint hostname minus its first label, "" for an IP
	username string
	password string
}

func newGuard(base http.RoundTripper, endpoint *url.URL, username, password string) *guard {
	host := endpoint.Hostname()
	parent := ""
	if i := strings.IndexByte(host, '.'); i > 0 && strings.Count(host, ".") >= 2 && !isIP(host) {
		parent = host[i+1:]
	}
	return &guard{
		base: base, scheme: endpoint.Scheme, host: host, parent: parent,
		username: username, password: password,
	}
}

func isIP(host string) bool {
	return strings.Trim(host, "0123456789.") == "" || strings.Contains(host, ":")
}

func (g *guard) hostAllowed(u *url.URL) bool {
	if u.Scheme != g.scheme {
		return false
	}
	h := u.Hostname()
	return h == g.host || (g.parent != "" && (h == g.parent || strings.HasSuffix(h, "."+g.parent)))
}

func (g *guard) RoundTrip(req *http.Request) (*http.Response, error) {
	if !allowedMethods[req.Method] {
		return nil, fmt.Errorf("%w: %s", ErrMethodRefused, req.Method)
	}
	if !g.hostAllowed(req.URL) {
		return nil, fmt.Errorf("%w: %s://%s", errHostRefused, req.URL.Scheme, req.URL.Host)
	}
	r := req.Clone(req.Context())
	r.SetBasicAuth(g.username, g.password)
	return g.base.RoundTrip(r)
}

// request is one WebDAV call: a method, a Depth, and an XML body.
type request struct {
	method string
	url    string
	depth  string
	body   string
}

// do sends r, following redirects itself so a PROPFIND or REPORT keeps its
// method and body (net/http turns a 301 or 302 into a GET), and retries on
// throttling. It returns the final URL, against which response hrefs resolve.
func (p *Provider) do(ctx context.Context, r request) (*url.URL, []byte, error) {
	u, err := url.Parse(r.url)
	if err != nil {
		return nil, nil, fmt.Errorf("caldav: bad url: %w", err)
	}
	for attempt := 0; ; attempt++ {
		final, body, retry, wait, err := p.follow(ctx, r, u)
		if err != nil {
			return nil, nil, err
		}
		if !retry {
			return final, body, nil
		}
		// Retry-After is honored exactly: when it is too long to wait out
		// here, or retries are spent, the caller gets the full wait.
		if wait > p.maxWait || attempt >= p.maxRetries {
			return nil, nil, fmt.Errorf("caldav: throttled after %d retries: %w", attempt, &provider.ThrottledError{RetryAfter: wait})
		}
		p.log.Warn("caldav throttled, backing off", "wait", wait.String())
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func (p *Provider) follow(ctx context.Context, r request, u *url.URL) (*url.URL, []byte, bool, time.Duration, error) {
	for hop := 0; ; hop++ {
		resp, err := p.send(ctx, r, u)
		if err != nil {
			return nil, nil, false, 0, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, p.maxBody))
		resp.Body.Close()
		if readErr != nil {
			return nil, nil, false, 0, fmt.Errorf("caldav: reading %s: %w", u.Redacted(), readErr)
		}

		switch code := resp.StatusCode; {
		case code == http.StatusMultiStatus || code == http.StatusOK:
			return u, body, false, 0, nil

		case code == http.StatusMovedPermanently || code == http.StatusFound ||
			code == http.StatusTemporaryRedirect || code == http.StatusPermanentRedirect:
			if hop >= maxRedirects {
				return nil, nil, false, 0, fmt.Errorf("caldav: too many redirects from %s", r.url)
			}
			loc, err := u.Parse(resp.Header.Get("Location"))
			if err != nil || resp.Header.Get("Location") == "" {
				return nil, nil, false, 0, fmt.Errorf("caldav: redirect from %s without a usable Location", u.Redacted())
			}
			u = loc

		case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
			return nil, nil, true, p.retryAfter(resp.Header.Get("Retry-After")), nil

		case code == http.StatusUnauthorized:
			return nil, nil, false, 0, fmt.Errorf("caldav: HTTP 401 from %s: %w", u.Host, provider.ErrUnauthorized)

		case code == http.StatusNotFound:
			return nil, nil, false, 0, fmt.Errorf("caldav: %s: %w", u.Redacted(), errNotFound)

		case (code == http.StatusForbidden || code == http.StatusConflict) && bytes.Contains(body, []byte("valid-sync-token")),
			code == http.StatusGone:
			return nil, nil, false, 0, fmt.Errorf("caldav: HTTP %d: %w", code, errSyncTokenInvalid)

		default:
			return nil, nil, false, 0, fmt.Errorf("caldav: HTTP %d from %s %s: %s", code, r.method, u.Redacted(), snippet(body))
		}
	}
}

func (p *Provider) send(ctx context.Context, r request, u *url.URL) (*http.Response, error) {
	reqCtx, cancel := context.WithTimeout(ctx, p.callTimeout)
	req, err := http.NewRequestWithContext(reqCtx, r.method, u.String(), strings.NewReader(r.body))
	if err != nil {
		cancel()
		return nil, fmt.Errorf("caldav: building request: %w", err)
	}
	req.Header.Set("Content-Type", `application/xml; charset="utf-8"`)
	if r.depth != "" {
		req.Header.Set("Depth", r.depth)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("caldav: %s %s: %w", r.method, u.Redacted(), err)
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func snippet(b []byte) string {
	const n = 512
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// retryAfter parses a Retry-After header (delta seconds or HTTP date), with
// minWait as a floor. A missing or unparseable value backs off by five times
// minWait.
func (p *Provider) retryAfter(h string) time.Duration {
	fallback := 5 * p.minWait
	h = strings.TrimSpace(h)
	if secs, err := strconv.Atoi(h); err == nil {
		return max(time.Duration(secs)*time.Second, p.minWait)
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(time.Until(t), p.minWait)
	}
	return max(fallback, p.minWait)
}

// The WebDAV and CalDAV response shapes Concordia reads (RFC 4918, 4791, 6578).

type multistatus struct {
	XMLName   xml.Name   `xml:"DAV: multistatus"`
	Responses []response `xml:"DAV: response"`
	SyncToken string     `xml:"DAV: sync-token"`
}

type response struct {
	Href      string     `xml:"DAV: href"`
	Status    string     `xml:"DAV: status"`
	Propstats []propstat `xml:"DAV: propstat"`
}

type propstat struct {
	Status string `xml:"DAV: status"`
	Prop   prop   `xml:"DAV: prop"`
}

type prop struct {
	CurrentUserPrincipal *hrefProp     `xml:"DAV: current-user-principal"`
	CalendarHomeSet      *hrefProp     `xml:"urn:ietf:params:xml:ns:caldav calendar-home-set"`
	DisplayName          string        `xml:"DAV: displayname"`
	ResourceType         *resourceType `xml:"DAV: resourcetype"`
	SupportedComps       *compSet      `xml:"urn:ietf:params:xml:ns:caldav supported-calendar-component-set"`
	ETag                 string        `xml:"DAV: getetag"`
	CalendarData         string        `xml:"urn:ietf:params:xml:ns:caldav calendar-data"`
	SyncToken            string        `xml:"DAV: sync-token"`
}

type hrefProp struct {
	Href string `xml:"DAV: href"`
}

type resourceType struct {
	Calendar *struct{} `xml:"urn:ietf:params:xml:ns:caldav calendar"`
}

type compSet struct {
	Comps []struct {
		Name string `xml:"name,attr"`
	} `xml:"urn:ietf:params:xml:ns:caldav comp"`
}

func parseMultistatus(body []byte) (*multistatus, error) {
	var ms multistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return nil, fmt.Errorf("caldav: decoding multistatus: %w", err)
	}
	return &ms, nil
}

// statusCode reads the code from a status line such as "HTTP/1.1 200 OK", or
// returns 0.
func statusCode(line string) int {
	f := strings.Fields(line)
	if len(f) < 2 {
		return 0
	}
	n, _ := strconv.Atoi(f[1])
	return n
}

// found merges the properties of a response's 200 propstats. A response with
// no propstat but a top-level 2xx status counts as found with no properties.
func (r response) found() (prop, bool) {
	var out prop
	ok := false
	for _, ps := range r.Propstats {
		if statusCode(ps.Status)/100 != 2 {
			continue
		}
		ok = true
		pp := ps.Prop
		if pp.CurrentUserPrincipal != nil {
			out.CurrentUserPrincipal = pp.CurrentUserPrincipal
		}
		if pp.CalendarHomeSet != nil {
			out.CalendarHomeSet = pp.CalendarHomeSet
		}
		if pp.DisplayName != "" {
			out.DisplayName = pp.DisplayName
		}
		if pp.ResourceType != nil {
			out.ResourceType = pp.ResourceType
		}
		if pp.SupportedComps != nil {
			out.SupportedComps = pp.SupportedComps
		}
		if pp.ETag != "" {
			out.ETag = pp.ETag
		}
		if pp.CalendarData != "" {
			out.CalendarData = pp.CalendarData
		}
		if pp.SyncToken != "" {
			out.SyncToken = pp.SyncToken
		}
	}
	if len(r.Propstats) == 0 && statusCode(r.Status)/100 == 2 {
		ok = true
	}
	return out, ok
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
