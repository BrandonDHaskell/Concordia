package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

const validConfig = `
[server]
listen      = "192.0.2.10:8080"
database    = "/var/lib/concordia/concordia.db"
window_back = "60d"
window_fwd  = "400d"

[[account]]
person    = "sam"
provider  = "google"
email     = "sam@example.com"
calendars = ["Family"]

[[account]]
person    = "alex"
provider  = "google"
email     = "alex@example.com"
calendars = ["alex@example.com", "Family"]

[[rule]]
match_calendar = "Work"
action         = "redact"

[[rule]]
match_title = "(?i)soccer|practice"
action      = "tag"
tag         = "kids"

[[view]]
name      = "no-work"
predicate = "not tag:work"
`

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	return path
}

func TestLoadValid(t *testing.T) {
	cfg, err := Load(writeConfig(t, validConfig))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.Listen != "192.0.2.10:8080" {
		t.Errorf("Listen = %q", cfg.Server.Listen)
	}
	if got := cfg.Server.WindowBack.Duration(); got != 60*24*time.Hour {
		t.Errorf("WindowBack = %v, want 1440h", got)
	}
	if got := cfg.Server.WindowFwd.Duration(); got != 400*24*time.Hour {
		t.Errorf("WindowFwd = %v, want 9600h", got)
	}
	if len(cfg.Accounts) != 2 {
		t.Fatalf("Accounts = %d, want 2", len(cfg.Accounts))
	}
	if len(cfg.Rules) != 2 || len(cfg.Views) != 1 {
		t.Errorf("Rules = %d, Views = %d", len(cfg.Rules), len(cfg.Views))
	}
}

func TestLoadExampleConfig(t *testing.T) {
	path := filepath.Join("..", "..", "deploy", "config.example.toml")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("example config not present: %v", err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("shipped example config does not validate: %v", err)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "missing listen",
			body: `[server]
database    = "/db"
window_back = "1d"
window_fwd  = "1d"`,
		},
		{
			name: "listen not host:port",
			body: `[server]
listen      = "8080"
database    = "/db"
window_back = "1d"
window_fwd  = "1d"`,
		},
		{
			name: "missing database",
			body: `[server]
listen      = "0.0.0.0:8080"
window_back = "1d"
window_fwd  = "1d"`,
		},
		{
			name: "zero window",
			body: `[server]
listen      = "0.0.0.0:8080"
database    = "/db"
window_back = "0d"
window_fwd  = "1d"`,
		},
		{
			name: "bad duration unit",
			body: `[server]
listen      = "0.0.0.0:8080"
database    = "/db"
window_back = "60x"
window_fwd  = "1d"`,
		},
		{
			name: "unknown key",
			body: `[server]
listen      = "0.0.0.0:8080"
database    = "/db"
window_back = "1d"
window_fwd  = "1d"
frobnicate  = true`,
		},
		{
			name: "unknown provider",
			body: serverOK + `
[[account]]
person   = "a"
provider = "yahoo"
email    = "a@example.com"`,
		},
		{
			name: "icloud endpoint over plain http",
			body: serverOK + `
[icloud]
endpoint = "http://caldav.example.com"`,
		},
		{
			name: "icloud endpoint not a url",
			body: serverOK + `
[icloud]
endpoint = "caldav.example.com"`,
		},
		{
			name: "invalid match_calendar regexp",
			body: serverOK + `
[[rule]]
match_calendar = "Work("
action         = "tag"
tag            = "work"`,
		},
		{
			name: "people sharing a feed name",
			body: serverOK + `
[[account]]
person   = "Mary Ann"
provider = "google"
email    = "one@example.com"

[[account]]
person   = "mary-ann"
provider = "google"
email    = "two@example.com"`,
		},
		{
			name: "views sharing a feed name",
			body: serverOK + `
[[view]]
name      = "No Work"
predicate = "not tag:work"

[[view]]
name      = "no-work"
predicate = "not tag:work"`,
		},
		{
			name: "person with no usable feed name",
			body: serverOK + `
[[account]]
person   = "日本"
provider = "google"
email    = "a@example.com"`,
		},
		{
			name: "same provider and email twice",
			body: serverOK + `
[[account]]
person    = "a"
provider  = "google"
email     = "a@example.com"
calendars = ["Family"]

[[account]]
person    = "b"
provider  = "google"
email     = " A@Example.com "
calendars = ["Other"]`,
		},
		{
			name: "ms-graph account without client_id",
			body: serverOK + `
[[account]]
person    = "a"
provider  = "ms-graph"
email     = "a@example.com"
calendars = ["Calendar"]`,
		},
		{
			name: "old provider name graph",
			body: serverOK + `
[ms-graph]
client_id = "app-guid"

[[account]]
person    = "a"
provider  = "graph"
email     = "a@example.com"
calendars = ["Calendar"]`,
		},
		{
			name: "removed name key",
			body: serverOK + `
[[account]]
person    = "a"
provider  = "google"
name      = "Gmail"
email     = "a@example.com"
calendars = ["Family"]`,
		},
		{
			name: "removed redact_calendars key",
			body: serverOK + `
[[account]]
person           = "a"
provider         = "google"
email            = "a@example.com"
calendars        = ["Work"]
redact_calendars = ["Work"]`,
		},
		{
			name: "email without @",
			body: serverOK + `
[[account]]
person    = "a"
provider  = "google"
email     = "alex"
calendars = ["Family"]`,
		},
		{
			name: "duplicate calendars entry",
			body: serverOK + `
[[account]]
person    = "a"
provider  = "google"
email     = "a@example.com"
calendars = ["Family", "Family"]`,
		},
		{
			name: "rule with no match",
			body: serverOK + `
[[rule]]
action = "exclude"`,
		},
		{
			name: "rule with two matches",
			body: serverOK + `
[[rule]]
match_calendar = "Work"
match_title    = "x"
action         = "exclude"`,
		},
		{
			name: "rule tag action without tag",
			body: serverOK + `
[[rule]]
match_title = "x"
action      = "tag"`,
		},
		{
			name: "rule bad regexp",
			body: serverOK + `
[[rule]]
match_title = "("
action      = "exclude"`,
		},
		{
			name: "unknown action",
			body: serverOK + `
[[rule]]
match_title = "x"
action      = "highlight"`,
		},
		{
			name: "duplicate view name",
			body: serverOK + `
[[view]]
name      = "dup"
predicate = "tag:a"

[[view]]
name      = "dup"
predicate = "tag:b"`,
		},
		{
			name: "view without predicate",
			body: serverOK + `
[[view]]
name = "empty"`,
		},
		{
			name: "view with unparseable predicate",
			body: serverOK + `
[[view]]
name      = "bad"
predicate = "tag:kids and"`,
		},
		{
			name: "blank calendars entry",
			body: serverOK + `
[[account]]
person    = "alex"
provider  = "google"
email     = "alex@example.com"
calendars = ["Work", " "]`,
		},
		{
			name: "view with unknown selector",
			body: serverOK + `
[[view]]
name      = "bad"
predicate = "color:red"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, tt.body)); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}
}

func TestLoadGraphAccount(t *testing.T) {
	body := serverOK + `
[ms-graph]
client_id = "app-guid"
tenant    = "organizations"

[[account]]
person    = "alex"
provider  = "ms-graph"
email     = "Alex@Example.com"
calendars = ["Calendar"]`

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Graph.ClientID != "app-guid" || cfg.Graph.Tenant != "organizations" {
		t.Errorf("graph settings = %+v", cfg.Graph)
	}
	if cfg.Accounts[0].Ref() != "ms-graph-alex-example-com" {
		t.Errorf("ref = %q", cfg.Accounts[0].Ref())
	}
}

func TestAccountActive(t *testing.T) {
	tests := []struct {
		name string
		a    Account
		want bool
	}{
		{"email and calendars", Account{Email: "a@example.com", Calendars: []string{"Family"}}, true},
		{"no email", Account{Calendars: []string{"Family"}}, false},
		{"blank email", Account{Email: "   ", Calendars: []string{"Family"}}, false},
		{"no calendars", Account{Email: "a@example.com"}, false},
		{"empty calendars", Account{Email: "a@example.com", Calendars: []string{}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.Active(); got != tt.want {
				t.Errorf("Active() = %v, want %v", got, tt.want)
			}
			if tt.a.IncludesCalendar("id", "Family") != tt.want {
				t.Errorf("IncludesCalendar(Family) = %v, want %v", !tt.want, tt.want)
			}
		})
	}
}

func TestInactiveAccountsLoadAndPullNothing(t *testing.T) {
	body := serverOK + `
[[account]]
person   = "alex"
provider = "google"

[[account]]
person   = "sam"
provider = "google"
email    = ""

[[account]]
person    = "pat"
provider  = "ms-graph"
email     = "pat@example.com"
calendars = []`

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v (an account with nothing to pull is skipped, not an error)", err)
	}
	if n := len(cfg.ActiveAccounts()); n != 0 {
		t.Errorf("ActiveAccounts = %d, want 0", n)
	}
}

func TestIncludesCalendar(t *testing.T) {
	body := serverOK + `
[[account]]
person    = "alex"
provider  = "google"
email     = "alex@example.com"
calendars = ["Family", "abc123@group.calendar.google.com"]`

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	a := cfg.Accounts[0]
	tests := []struct {
		remoteID, name string
		want           bool
	}{
		{"primary", "Family", true},                          // by display name
		{"abc123@group.calendar.google.com", "Shared", true}, // by remote id
		{"primary", "Work", false},
		{"primary", "family", false}, // exact match only
	}
	for _, tt := range tests {
		if got := a.IncludesCalendar(tt.remoteID, tt.name); got != tt.want {
			t.Errorf("IncludesCalendar(%q, %q) = %v, want %v", tt.remoteID, tt.name, got, tt.want)
		}
	}
	if !a.MatchesEmail(" ALEX@example.com") || a.MatchesEmail("sam@example.com") {
		t.Error("MatchesEmail should ignore case and spaces and nothing else")
	}
}

func TestSyncSection(t *testing.T) {
	body := serverOK + `
[sync]
enabled       = false
interval      = "45s"
degraded_after = 3
`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SchedulerEnabled() {
		t.Error("scheduler should be disabled")
	}
	if cfg.Sync.Interval.Duration() != 45*time.Second {
		t.Errorf("interval = %v", cfg.Sync.Interval.Duration())
	}

	// Unset [sync] -> scheduler enabled by default.
	def, _ := Load(writeConfig(t, serverOK))
	if !def.SchedulerEnabled() {
		t.Error("scheduler should default to enabled")
	}

	if _, err := Load(writeConfig(t, serverOK+"\n[sync]\ndegraded_after = -1\n")); err == nil {
		t.Error("negative degraded_after should fail validation")
	}
}

func TestSyncFullResync(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    time.Duration
		wantErr bool
	}{
		{name: "unset takes the scheduler default", body: "", want: 0},
		{name: "explicit", body: `full_resync = "12h"`, want: 12 * time.Hour},
		{name: "negative", body: `full_resync = "-1h"`, wantErr: true},
		{name: "shorter than interval", body: "interval = \"5m\"\nfull_resync = \"1m\"", wantErr: true},
		{name: "equal to interval", body: "interval = \"5m\"\nfull_resync = \"5m\"", want: 5 * time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, serverOK+"\n[sync]\n"+tt.body+"\n"))
			if tt.wantErr {
				if err == nil {
					t.Fatal("want a validation error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.Sync.FullResync.Duration(); got != tt.want {
				t.Errorf("full_resync = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestServeTimezone(t *testing.T) {
	cfg, err := Load(writeConfig(t, serverOK+"\n[serve]\ntimezone = \"America/Los_Angeles\"\n"))
	if err != nil {
		t.Fatalf("valid zone: %v", err)
	}
	if cfg.Serve.Location().String() != "America/Los_Angeles" {
		t.Errorf("Location = %s", cfg.Serve.Location())
	}

	if _, err := Load(writeConfig(t, serverOK+"\n[serve]\n")); err != nil {
		t.Errorf("empty [serve] should be fine: %v", err)
	}
	if _, err := Load(writeConfig(t, serverOK+"\n[serve]\ntimezone = \"Mars/Olympus\"\n")); err == nil {
		t.Error("bad timezone should fail validation")
	}
}

func TestAccountRef(t *testing.T) {
	tests := []struct {
		name string
		a    Account
		want string
	}{
		{name: "google", a: Account{Provider: "google", Email: "alex@example.com"}, want: "google-alex-example-com"},
		{name: "same email, other provider", a: Account{Provider: "ms-graph", Email: "alex@example.com"}, want: "ms-graph-alex-example-com"},
		{name: "case and spaces ignored", a: Account{Provider: "google", Email: " Alex@Example.COM "}, want: "google-alex-example-com"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.Ref(); got != tt.want {
				t.Errorf("Ref() = %q, want %q", got, tt.want)
			}
		})
	}
}

const serverOK = `[server]
listen      = "0.0.0.0:8080"
database    = "/db"
window_back = "1d"
window_fwd  = "1d"
`

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{in: "60d", want: 60 * 24 * time.Hour},
		{in: "1d12h", want: 36 * time.Hour},
		{in: "90m", want: 90 * time.Minute},
		{in: "  2d  ", want: 48 * time.Hour},
		{in: "", wantErr: true},
		{in: "5", wantErr: true},
		{in: "d", wantErr: true},
		{in: "1d5x", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseDuration(tt.in)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseDuration(%q) = %v, want error", tt.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseDuration(%q): %v", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("parseDuration(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestICloudAccount(t *testing.T) {
	cfg := mustLoad(t, serverOK+`
[[account]]
person    = "alex"
provider  = "icloud"
email     = "alex@example.com"
calendars = ["Family"]`)
	if len(cfg.Accounts) != 1 || !cfg.Accounts[0].Active() {
		t.Fatalf("accounts = %+v", cfg.Accounts)
	}
	if got := cfg.ICloud.EndpointOrDefault(); got != DefaultICloudEndpoint {
		t.Errorf("endpoint = %q, want the iCloud default", got)
	}
	for _, ep := range []string{"http://127.0.0.1:8443", "http://localhost:8443", "https://caldav.example.com"} {
		cfg := mustLoad(t, serverOK+"[icloud]\nendpoint = \""+ep+"\"\n")
		if cfg.ICloud.EndpointOrDefault() != ep {
			t.Errorf("endpoint %q not kept", ep)
		}
	}
}

func mustLoad(t *testing.T, body string) *Config {
	t.Helper()
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}
