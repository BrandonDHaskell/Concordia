package metrics

import (
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func text(t *testing.T, r *Registry) string {
	t.Helper()
	var b strings.Builder
	if err := r.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestWriteText(t *testing.T) {
	r := NewRegistry()
	syncs := r.Counter("syncs_total", "Syncs run.", "calendar", "result")
	last := r.Gauge("last_duration_seconds", "Duration of the last sync.")
	r.GaugeFunc("db_size_bytes", "Database size.", func() (float64, bool) { return 4096, true })
	r.GaugeFunc("backup_age_seconds", "Unknown here.", func() (float64, bool) { return 0, false })

	syncs.Inc("work", "ok")
	syncs.Inc("home", "ok")
	syncs.Add(2, "home", "ok")
	syncs.Inc("home", "error")
	last.Set(0.25)

	want := `# HELP syncs_total Syncs run.
# TYPE syncs_total counter
syncs_total{calendar="home",result="error"} 1
syncs_total{calendar="home",result="ok"} 3
syncs_total{calendar="work",result="ok"} 1
# HELP last_duration_seconds Duration of the last sync.
# TYPE last_duration_seconds gauge
last_duration_seconds 0.25
# HELP db_size_bytes Database size.
# TYPE db_size_bytes gauge
db_size_bytes 4096
`
	if got := text(t, r); got != want {
		t.Errorf("output mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestEscaping(t *testing.T) {
	r := NewRegistry()
	g := r.Gauge("g", "Line one\nback\\slash.", "name")
	g.Set(1, "say \"hi\"\nC:\\cal")

	want := `# HELP g Line one\nback\\slash.
# TYPE g gauge
g{name="say \"hi\"\nC:\\cal"} 1
`
	if got := text(t, r); got != want {
		t.Errorf("output mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestFormatValue(t *testing.T) {
	tests := []struct {
		v    float64
		want string
	}{
		{0, "0"},
		{42, "42"},
		{0.5, "0.5"},
		{1.7e9, "1.7e+09"},
		{math.Inf(1), "+Inf"},
		{math.Inf(-1), "-Inf"},
		{math.NaN(), "NaN"},
	}
	for _, tt := range tests {
		if got := formatValue(tt.v); got != tt.want {
			t.Errorf("formatValue(%v) = %q, want %q", tt.v, got, tt.want)
		}
	}
}

func TestRegisterPanics(t *testing.T) {
	tests := []struct {
		name string
		fn   func(r *Registry)
	}{
		{"duplicate", func(r *Registry) { r.Counter("a", ""); r.Gauge("a", "") }},
		{"bad metric name", func(r *Registry) { r.Counter("1a", "") }},
		{"colon", func(r *Registry) { r.Counter("a:b", "") }},
		{"bad label", func(r *Registry) { r.Counter("a", "", "bad-label") }},
		{"reserved label", func(r *Registry) { r.Counter("a", "", "__x") }},
		{"label count", func(r *Registry) { r.Counter("a", "", "x").Inc() }},
		{"negative add", func(r *Registry) { r.Counter("a", "").Add(-1) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("did not panic")
				}
			}()
			tt.fn(NewRegistry())
		})
	}
}

func TestConcurrentUpdates(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("c_total", "", "k")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 1000 {
				c.Inc("x")
				_ = text(t, r)
			}
		})
	}
	wg.Wait()
	if got := text(t, r); !strings.Contains(got, `c_total{k="x"} 8000`) {
		t.Errorf("got:\n%s", got)
	}
}

func TestHandler(t *testing.T) {
	r := NewRegistry()
	r.Gauge("up", "").Set(1)
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "up 1\n") {
		t.Errorf("body:\n%s", rec.Body.String())
	}
}
