package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/store"
)

func TestApplyRedaction(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "c.db")
	seedForOccurrences(t, dbPath) // account "gmail": calendars Work ("w") and Family ("f")

	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(`
[server]
listen      = "127.0.0.1:8097"
database    = "`+dbPath+`"
window_back = "60d"
window_fwd  = "400d"

[[account]]
person           = "brandon"
provider         = "google"
name             = "Gmail"
redact_calendars = ["Work", "Typo"]

[[account]]
person   = "kim"
provider = "google"
name     = "Not authorized yet"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if err := applyRedaction(ctx, cfg, st, log); err != nil {
		t.Fatalf("applyRedaction: %v", err)
	}

	acct, err := st.AccountByCredentialRef(ctx, "gmail")
	if err != nil {
		t.Fatal(err)
	}
	cals, err := st.Calendars(ctx, acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cals {
		if want := c.DisplayName == "Work"; c.Redact != want {
			t.Errorf("%s: redact = %v, want %v", c.DisplayName, c.Redact, want)
		}
	}

	// The Work calendar's stored detail is gone; Family's is untouched.
	rows, err := st.Occurrences(ctx, store.OccurrenceQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.CalendarName == "Work" {
			t.Errorf("Work occurrence %q survived the scrub", r.Summary)
		}
	}
	if len(rows) == 0 {
		t.Error("Family occurrences were cleared too")
	}

	out := logs.String()
	if !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "entry=Typo") {
		t.Errorf("unmatched entry not reported as an error:\n%s", out)
	}
	if strings.Contains(out, "entry=Work") {
		t.Errorf("matched entry reported as unmatched:\n%s", out)
	}

	// A second run changes nothing.
	logs.Reset()
	if err := applyRedaction(ctx, cfg, st, log); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "redaction changed") {
		t.Errorf("second run changed a flag again:\n%s", logs.String())
	}
}
