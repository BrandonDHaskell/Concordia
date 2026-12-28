package web

import (
	"html/template"
	"io/fs"
	"regexp"
	"slices"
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
	for _, name := range []string{"static/htmx.min.js", "static/app.css", "static/app.js", "static/theme.js"} {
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

// cssBlock returns the declarations between the first "{" after marker and
// the matching "}".
func cssBlock(t *testing.T, css, marker string) string {
	t.Helper()
	i := strings.Index(css, marker)
	if i < 0 {
		t.Fatalf("app.css has no %q block", marker)
	}
	rest := css[i+len(marker):]
	open := strings.Index(rest, "{")
	end := strings.Index(rest[open:], "}")
	return rest[open+1 : open+end]
}

var cssVar = regexp.MustCompile(`(?m)^\s*(--[a-z0-9-]+):`)

func varNames(block string) []string {
	var out []string
	for _, m := range cssVar.FindAllStringSubmatch(block, -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	return out
}

// TestThemesDefineTheSameColors guards the light theme: it is written twice
// (chosen explicitly, and auto on a light device), and a variable missing from
// a theme would silently fall back to the dark value.
func TestThemesDefineTheSameColors(t *testing.T) {
	b, err := fs.ReadFile(Static, "static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	dark := cssBlock(t, css, ":root ")
	light := cssBlock(t, css, `:root[data-theme="light"]`)
	auto := cssBlock(t, css, `:root:not([data-theme="dark"])`)

	if !slices.Equal(varNames(dark), varNames(light)) {
		t.Errorf("light theme variables %v differ from dark %v", varNames(light), varNames(dark))
	}
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if norm(light) != norm(auto) {
		t.Error("the explicit light theme and the auto light theme differ")
	}
	for _, block := range []string{dark, light} {
		if !strings.Contains(block, "color-scheme:") {
			t.Error("a theme does not set color-scheme")
		}
	}
	if !strings.Contains(css, "@media (prefers-color-scheme: light)") {
		t.Error("auto does not follow the device's light setting")
	}
	// Outside the theme blocks, colors come from variables.
	rules := css[strings.Index(css, "* { box-sizing"):]
	if m := regexp.MustCompile(`#[0-9a-fA-F]{3,6}\b|rgba?\(`).FindString(rules); m != "" {
		t.Errorf("hard-coded color %q outside the theme blocks", m)
	}
}

func TestThemeScriptCyclesAndRemembers(t *testing.T) {
	b, err := fs.ReadFile(Static, "static/theme.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{
		`{ auto: "light", light: "dark", dark: "auto" }`,
		"localStorage",
		`"htmx:afterSwap"`, // the header, and its button, is replaced on live updates
		`removeAttribute("data-theme")`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("theme.js missing %q", want)
		}
	}
}
