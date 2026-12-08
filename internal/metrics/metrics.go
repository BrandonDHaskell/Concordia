// Package metrics is a small registry of counters and gauges served in the
// Prometheus text exposition format (version 0.0.4). It is hand-written to keep
// the dependency list short: Concordia needs a few dozen series, not a client
// library. Output is readable with curl and scrapeable by Prometheus as-is.
package metrics

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type kind string

const (
	kindCounter kind = "counter"
	kindGauge   kind = "gauge"
)

// Registry holds metric families in registration order.
type Registry struct {
	mu       sync.Mutex
	families []*family
	names    map[string]bool
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{names: make(map[string]bool)}
}

type family struct {
	name   string
	help   string
	kind   kind
	labels []string

	mu     sync.Mutex
	series map[string]*series // key: label values joined by \xff

	fn func() (float64, bool) // set for GaugeFunc families
}

type series struct {
	values []string
	v      float64
}

// Counter is a family of monotonically increasing values.
type Counter struct{ f *family }

// Gauge is a family of values that can go up and down.
type Gauge struct{ f *family }

// Counter registers a counter family. It panics on a duplicate or invalid
// name, which is a programming error caught at startup.
func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	return &Counter{r.register(name, help, kindCounter, labels, nil)}
}

// Gauge registers a gauge family.
func (r *Registry) Gauge(name, help string, labels ...string) *Gauge {
	return &Gauge{r.register(name, help, kindGauge, labels, nil)}
}

// GaugeFunc registers an unlabelled gauge whose value is read at scrape time.
// When fn reports false the gauge is left out of that scrape, which is how
// Prometheus expects "unknown" to look.
func (r *Registry) GaugeFunc(name, help string, fn func() (float64, bool)) {
	r.register(name, help, kindGauge, nil, fn)
}

func (r *Registry) register(name, help string, k kind, labels []string, fn func() (float64, bool)) *family {
	if !validName(name) {
		panic("metrics: invalid metric name " + strconv.Quote(name))
	}
	for _, l := range labels {
		if !validName(l) || strings.HasPrefix(l, "__") {
			panic("metrics: invalid label name " + strconv.Quote(l))
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.names[name] {
		panic("metrics: duplicate metric " + strconv.Quote(name))
	}
	r.names[name] = true
	f := &family{
		name: name, help: help, kind: k,
		labels: slices.Clone(labels),
		series: make(map[string]*series),
		fn:     fn,
	}
	r.families = append(r.families, f)
	return f
}

// Add increases the counter for the given label values by v, which must not
// be negative.
func (c *Counter) Add(v float64, values ...string) {
	if v < 0 {
		panic("metrics: counter decreased")
	}
	c.f.update(values, func(s *series) { s.v += v })
}

// Inc adds 1.
func (c *Counter) Inc(values ...string) { c.Add(1, values...) }

// Set sets the gauge for the given label values.
func (g *Gauge) Set(v float64, values ...string) {
	g.f.update(values, func(s *series) { s.v = v })
}

func (f *family) update(values []string, fn func(*series)) {
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d label values, got %d", f.name, len(f.labels), len(values)))
	}
	key := strings.Join(values, "\xff")
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.series[key]
	if !ok {
		s = &series{values: slices.Clone(values)}
		f.series[key] = s
	}
	fn(s)
}

// WriteText writes every family in the text exposition format. Families are
// in registration order and series are sorted by label values, so the output
// is stable between scrapes.
func (r *Registry) WriteText(w io.Writer) error {
	r.mu.Lock()
	fams := slices.Clone(r.families)
	r.mu.Unlock()

	bw := bufio.NewWriter(w)
	for _, f := range fams {
		f.write(bw)
	}
	return bw.Flush()
}

func (f *family) write(w *bufio.Writer) {
	type row struct {
		values []string
		v      float64
	}
	var rows []row
	if f.fn != nil {
		v, ok := f.fn()
		if !ok {
			return
		}
		rows = append(rows, row{v: v})
	} else {
		f.mu.Lock()
		for _, s := range f.series {
			rows = append(rows, row{values: s.values, v: s.v})
		}
		f.mu.Unlock()
		slices.SortFunc(rows, func(a, b row) int { return slices.Compare(a.values, b.values) })
	}

	fmt.Fprintf(w, "# HELP %s %s\n", f.name, escapeHelp(f.help))
	fmt.Fprintf(w, "# TYPE %s %s\n", f.name, f.kind)
	for _, r := range rows {
		w.WriteString(f.name)
		if len(r.values) > 0 {
			w.WriteByte('{')
			for i, name := range f.labels {
				if i > 0 {
					w.WriteByte(',')
				}
				fmt.Fprintf(w, "%s=\"%s\"", name, escapeLabel(r.values[i]))
			}
			w.WriteByte('}')
		}
		w.WriteByte(' ')
		w.WriteString(formatValue(r.v))
		w.WriteByte('\n')
	}
}

// Handler serves the registry at a GET endpoint.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = r.WriteText(w)
	})
}

func formatValue(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func escapeHelp(s string) string  { return helpEscaper.Replace(s) }
func escapeLabel(s string) string { return labelEscaper.Replace(s) }

// validName reports whether s matches [a-zA-Z_][a-zA-Z0-9_]*. Colons are
// legal in metric names but reserved for recording rules, so they are refused.
func validName(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c == '_', 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z':
		case i > 0 && '0' <= c && c <= '9':
		default:
			return false
		}
	}
	return true
}
