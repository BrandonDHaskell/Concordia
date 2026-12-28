package web

import (
	"html/template"
	"io/fs"
	"strings"
	"testing"
)

func TestTemplatesParse(t *testing.T) {
	// The server supplies asset; parsing only needs the name defined.
	funcs := template.FuncMap{"asset": func(string) string { return "" }}
	_, err := template.New("").Funcs(funcs).ParseFS(Templates, "templates/*.html")
	if err != nil {
		t.Fatalf("templates do not parse: %v", err)
	}
}

func TestStaticAssetsPresent(t *testing.T) {
	for _, name := range []string{"static/htmx.min.js", "static/app.css", "static/app.js"} {
		if _, err := fs.Stat(Static, name); err != nil {
			t.Errorf("missing asset %s: %v", name, err)
		}
	}
}

// TestLiveUpdateFetchesFragment guards the SSE refresh target. Fetching the
// current path instead ("/") swaps the whole layout into #view, which re-runs
// app.js and opens another EventSource on every change.
func TestLiveUpdateFetchesFragment(t *testing.T) {
	b, err := fs.ReadFile(Static, "static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	if !strings.Contains(js, `"/view" + location.search`) {
		t.Error("app.js must refresh from the /view fragment")
	}
	if strings.Contains(js, "location.pathname") {
		t.Error("app.js refreshes from location.pathname, which returns the full page")
	}
}
