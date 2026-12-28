// Package config loads and validates the Concordia TOML configuration once at
// startup. A malformed or incomplete config is a boot-time failure, never a
// first-sync surprise.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/rules"
	"github.com/bhaskell/Concordia/internal/slug"
	"github.com/bhaskell/Concordia/internal/views"
)

// Config is the fully parsed and validated configuration.
type Config struct {
	Server   Server    `toml:"server"`
	Serve    Serve     `toml:"serve"`
	Sync     Sync      `toml:"sync"`
	Google   Google    `toml:"google"`
	Graph    Graph     `toml:"ms-graph"`
	ICloud   ICloud    `toml:"icloud"`
	Accounts []Account `toml:"account"`
	Rules    []Rule    `toml:"rule"`
	Views    []View    `toml:"view"`
}

// Sync configures the background scheduler that polls each calendar. Zero
// durations take the scheduler's built-in defaults.
type Sync struct {
	// Enabled turns the scheduler on. Nil (unset) means enabled.
	Enabled       *bool    `toml:"enabled"`
	Interval      Duration `toml:"interval"`       // base poll interval per calendar
	Jitter        Duration `toml:"jitter"`         // random spread added to each wait
	MaxBackoff    Duration `toml:"max_backoff"`    // cap on backoff after failures
	DegradedAfter int      `toml:"degraded_after"` // consecutive failures before "degraded"
	Rescan        Duration `toml:"rescan"`         // how often to re-list each account's calendars from its provider
	// FullResync is how often each calendar re-fetches its whole window
	// instead of a delta, which slides the window forward.
	FullResync Duration `toml:"full_resync"`
}

// SchedulerEnabled reports whether the background scheduler should run.
func (c *Config) SchedulerEnabled() bool {
	return c.Sync.Enabled == nil || *c.Sync.Enabled
}

// Serve holds output-side settings.
type Serve struct {
	// SummaryPrefix prepends "[owner] " to every event summary in CalDAV
	// collections and ICS feeds, for clients that show one merged calendar.
	SummaryPrefix bool `toml:"summary_prefix"`
	// Timezone is the IANA zone the web view renders timed events in (the
	// household's wall-clock zone). Empty means the host's local zone.
	Timezone string `toml:"timezone"`
}

// Location returns the display zone for the web view. It never errors after
// config validation.
func (s Serve) Location() *time.Location {
	if s.Timezone == "" || s.Timezone == "Local" {
		return time.Local
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return time.Local
	}
	return loc
}

// People returns the distinct persons across all accounts, in first-seen order.
func (c *Config) People() []string {
	seen := make(map[string]bool)
	var out []string
	for _, a := range c.Accounts {
		if a.Person != "" && !seen[a.Person] {
			seen[a.Person] = true
			out = append(out, a.Person)
		}
	}
	return out
}

// Google holds settings shared by all Google accounts.
type Google struct {
	// CredentialFile is a dev fallback path to the downloaded OAuth client
	// secret. In production the secret comes from the systemd credential
	// "google_oauth" instead.
	CredentialFile string `toml:"credential_file"`
}

// Graph holds settings shared by all Microsoft Graph accounts. The client id
// and tenant are not secrets (a Graph app is a public client), so they live in
// config; there is no client secret.
type Graph struct {
	ClientID string `toml:"client_id"`
	// Tenant is "common", "organizations", "consumers", or a directory
	// (tenant) ID. Empty is treated as "common".
	Tenant string `toml:"tenant"`
}

// ICloud holds settings shared by all iCloud accounts. Each account's
// app-specific password is stored by "concordiad auth icloud", never here.
type ICloud struct {
	// Endpoint is the CalDAV service discovery starts from. Empty means
	// https://caldav.icloud.com; another value is for testing against a
	// local server.
	Endpoint string `toml:"endpoint"`
}

// DefaultICloudEndpoint is where discovery starts when [icloud] endpoint is
// not set.
const DefaultICloudEndpoint = "https://caldav.icloud.com"

// EndpointOrDefault returns the configured endpoint, or the iCloud default.
func (i ICloud) EndpointOrDefault() string {
	if i.Endpoint == "" {
		return DefaultICloudEndpoint
	}
	return i.Endpoint
}

// validate requires https, except to a loopback host: the account's password
// goes to this endpoint with every request.
func (i ICloud) validate() error {
	if i.Endpoint == "" {
		return nil
	}
	u, err := url.Parse(i.Endpoint)
	if err != nil || u.Host == "" {
		return fmt.Errorf("endpoint %q is not a URL", i.Endpoint)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); (ip != nil && ip.IsLoopback()) || u.Hostname() == "localhost" {
			return nil
		}
	}
	return fmt.Errorf("endpoint %q must use https", i.Endpoint)
}

// Server holds process-wide settings.
type Server struct {
	Listen     string   `toml:"listen"`
	Database   string   `toml:"database"`
	WindowBack Duration `toml:"window_back"`
	WindowFwd  Duration `toml:"window_fwd"`
}

// Account is one provider login belonging to one person, identified by its
// email address. Only the calendars it lists are synced: an account with no
// email or no calendars pulls nothing. Credentials are never stored here; the
// token file is named from Ref.
type Account struct {
	Person   string `toml:"person"`
	Provider string `toml:"provider"`
	Email    string `toml:"email"`
	// Calendars lists the calendars to sync, by display name or remote id.
	// Every other calendar of the account is ignored, including ones added
	// later, and nothing from it is stored.
	Calendars []string `toml:"calendars"`
}

// Active reports whether the account pulls anything: it needs an email and at
// least one calendar. An inactive account is skipped, never an error.
func (a Account) Active() bool {
	return strings.TrimSpace(a.Email) != "" && len(a.Calendars) > 0
}

// IncludesCalendar reports whether a calendar of this account, identified by
// its remote id and display name, is listed in calendars. An inactive account
// includes nothing.
func (a Account) IncludesCalendar(remoteID, displayName string) bool {
	if !a.Active() {
		return false
	}
	for _, name := range a.Calendars {
		if name == remoteID || name == displayName {
			return true
		}
	}
	return false
}

// Label is how the account is named in logs and the web view: its email.
func (a Account) Label() string { return strings.TrimSpace(a.Email) }

// Ref returns the account's credential ref, a single safe filename component
// built from the provider and email, since one address can be both a Google
// and a Microsoft login.
func (a Account) Ref() string {
	return slug.Make(a.Provider + "-" + strings.ToLower(strings.TrimSpace(a.Email)))
}

// MatchesEmail reports whether email is this account's address, ignoring case
// and surrounding space.
func (a Account) MatchesEmail(email string) bool {
	mine := strings.TrimSpace(a.Email)
	return mine != "" && strings.EqualFold(mine, strings.TrimSpace(email))
}

// ActiveAccounts returns the accounts that pull calendars, in config order.
func (c *Config) ActiveAccounts() []Account {
	var out []Account
	for _, a := range c.Accounts {
		if a.Active() {
			out = append(out, a)
		}
	}
	return out
}

// Rule matches occurrences and applies an action during materialization.
// Exactly one match_* field must be set.
type Rule struct {
	MatchCalendar string `toml:"match_calendar"`
	MatchTitle    string `toml:"match_title"`
	MatchLocation string `toml:"match_location"`
	Action        string `toml:"action"`
	Tag           string `toml:"tag"`
}

// View is a named predicate over owner and tags with a stable feed URL.
type View struct {
	Name      string `toml:"name"`
	Predicate string `toml:"predicate"`
}

// Load reads, decodes, and validates the config file at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	var cfg Config
	md, err := toml.Decode(string(b), &cfg)
	if err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown keys in config %s: %v", path, undecoded)
	}

	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) validate() error {
	if err := c.Server.validate(); err != nil {
		return fmt.Errorf("[server]: %w", err)
	}
	if tz := c.Serve.Timezone; tz != "" && tz != "Local" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("[serve]: timezone %q: %w", tz, err)
		}
	}
	if err := c.ICloud.validate(); err != nil {
		return fmt.Errorf("[icloud]: %w", err)
	}
	if c.Sync.DegradedAfter < 0 {
		return fmt.Errorf("[sync]: degraded_after must not be negative")
	}
	for name, d := range map[string]Duration{
		"interval": c.Sync.Interval, "max_backoff": c.Sync.MaxBackoff, "rescan": c.Sync.Rescan,
		"full_resync": c.Sync.FullResync,
	} {
		if d.Duration() < 0 {
			return fmt.Errorf("[sync]: %s must not be negative", name)
		}
	}
	if fr, iv := c.Sync.FullResync.Duration(), c.Sync.Interval.Duration(); fr > 0 && iv > 0 && fr < iv {
		return fmt.Errorf("[sync]: full_resync (%s) must not be shorter than interval (%s)", fr, iv)
	}
	seenRef := make(map[string]int, len(c.Accounts))
	for i, a := range c.Accounts {
		if err := a.validate(); err != nil {
			return fmt.Errorf("[[account]] %d (%q): %w", i, a.Label(), err)
		}
		if strings.TrimSpace(a.Email) == "" {
			continue
		}
		if prev, ok := seenRef[a.Ref()]; ok {
			return fmt.Errorf("[[account]] %d (%q): same provider and email as [[account]] %d", i, a.Label(), prev)
		}
		seenRef[a.Ref()] = i

		if a.Active() && a.Provider == model.ProviderGraph && c.Graph.ClientID == "" {
			return fmt.Errorf("[[account]] %d (%q): provider %q requires [ms-graph] client_id", i, a.Label(), a.Provider)
		}
	}
	// Compiling is the validation: one definition of a valid rule, shared
	// with the engine that runs them. Its errors name the rule ("rule 0: ...").
	if _, err := rules.Compile(c.RuleSpecs()); err != nil {
		return err
	}
	seen := make(map[string]bool, len(c.Views))
	for i, v := range c.Views {
		if err := v.validate(); err != nil {
			return fmt.Errorf("[[view]] %d (%q): %w", i, v.Name, err)
		}
		if seen[v.Name] {
			return fmt.Errorf("[[view]] %d: duplicate view name %q", i, v.Name)
		}
		seen[v.Name] = true
	}
	return c.validateSlugs()
}

// validateSlugs checks the names people and views are served under. Two names
// that reduce to the same slug ("Mary Ann" and "mary-ann") would share a feed
// URL and a CalDAV collection, with one silently hiding the other, and a name
// with no ASCII letters or digits has no usable slug at all.
func (c *Config) validateSlugs() error {
	owner := make(map[string]string)
	check := func(kind, name, s string) error {
		if s == "p-" || s == "v-" {
			return fmt.Errorf("%s %q has no ASCII letters or digits to build its feed name from", kind, name)
		}
		if prev, ok := owner[s]; ok {
			return fmt.Errorf("%s %q and %s share the feed name %q; rename one", kind, name, prev, s)
		}
		owner[s] = fmt.Sprintf("%s %q", kind, name)
		return nil
	}
	for _, p := range c.People() {
		if err := check("person", p, slug.Person(p)); err != nil {
			return err
		}
	}
	for _, v := range c.Views {
		if err := check("view", v.Name, slug.View(v.Name)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) validate() error {
	if s.Listen == "" {
		return fmt.Errorf("listen is required")
	}
	if _, _, err := net.SplitHostPort(s.Listen); err != nil {
		return fmt.Errorf("listen %q is not host:port: %w", s.Listen, err)
	}
	if s.Database == "" {
		return fmt.Errorf("database is required")
	}
	if s.WindowBack.Duration() <= 0 {
		return fmt.Errorf("window_back must be positive")
	}
	if s.WindowFwd.Duration() <= 0 {
		return fmt.Errorf("window_fwd must be positive")
	}
	return nil
}

func (a *Account) validate() error {
	if a.Person == "" {
		return fmt.Errorf("person is required")
	}
	if e := strings.TrimSpace(a.Email); e != "" && !strings.Contains(e, "@") {
		return fmt.Errorf("email %q is not an email address", e)
	}
	seen := make(map[string]bool, len(a.Calendars))
	for _, name := range a.Calendars {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("calendars has an empty entry")
		}
		if seen[name] {
			return fmt.Errorf("calendars lists %q twice", name)
		}
		seen[name] = true
	}
	switch a.Provider {
	case model.ProviderGoogle, model.ProviderGraph, model.ProviderICloud:
	case "":
		return fmt.Errorf("provider is required")
	default:
		return fmt.Errorf("unknown provider %q", a.Provider)
	}
	return nil
}

func (v *View) validate() error {
	if v.Name == "" {
		return fmt.Errorf("name is required")
	}
	if v.Predicate == "" {
		return fmt.Errorf("predicate is required")
	}
	if _, err := views.Parse(v.Predicate); err != nil {
		return fmt.Errorf("predicate: %w", err)
	}
	return nil
}

// RuleSpecs returns the config rules in the form the rules engine compiles.
func (c *Config) RuleSpecs() []rules.Spec {
	specs := make([]rules.Spec, len(c.Rules))
	for i, r := range c.Rules {
		specs[i] = rules.Spec{
			MatchCalendar: r.MatchCalendar,
			MatchTitle:    r.MatchTitle,
			MatchLocation: r.MatchLocation,
			Action:        r.Action,
			Tag:           r.Tag,
		}
	}
	return specs
}

// ParsedViews returns the config views with their predicates compiled.
func (c *Config) ParsedViews() ([]ParsedView, error) {
	out := make([]ParsedView, 0, len(c.Views))
	for _, v := range c.Views {
		pred, err := views.Parse(v.Predicate)
		if err != nil {
			return nil, fmt.Errorf("view %q: %w", v.Name, err)
		}
		out = append(out, ParsedView{Name: v.Name, Predicate: pred})
	}
	return out, nil
}

// ParsedView is a named view with a compiled predicate.
type ParsedView struct {
	Name      string
	Predicate views.Predicate
}
