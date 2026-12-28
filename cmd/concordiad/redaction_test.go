package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/bhaskell/Concordia/internal/config"
	"github.com/bhaskell/Concordia/internal/model"
)

func TestApplyRedaction(t *testing.T) {
	st, ctx := openTestStore(t)
	alex := config.Account{Person: "alex", Provider: model.ProviderGoogle, Email: "alex@example.com", Calendars: []string{"Work", "Family"}}
	notYet := config.Account{Person: "sam", Provider: model.ProviderGoogle, Email: "sam@example.com", Calendars: []string{"Family"}}
	cals := seedAccount(t, ctx, st, alex, "Work", "Family")
	policy := redactionPolicy{alex.Ref(): {"Work", "Typo"}}

	summary := func(calID int64) string {
		t.Helper()
		var s string
		if err := st.DB().QueryRowContext(ctx, `SELECT summary FROM events WHERE calendar_id = ?`, calID).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if err := applyRedaction(ctx, []config.Account{alex, notYet}, policy, st, log); err != nil {
		t.Fatalf("applyRedaction: %v", err)
	}

	for name, cal := range cals {
		got, err := st.CalendarByID(ctx, cal.ID)
		if err != nil {
			t.Fatal(err)
		}
		if want := name == "Work"; got.Redact != want {
			t.Errorf("%s: redact = %v, want %v", name, got.Redact, want)
		}
	}
	if got := summary(cals["Work"].ID); got != model.RedactedSummary {
		t.Errorf("Work event summary = %q, want scrubbed", got)
	}
	if got := summary(cals["Family"].ID); got != "Family event" {
		t.Errorf("Family event summary = %q, want untouched", got)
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
	if err := applyRedaction(ctx, []config.Account{alex, notYet}, policy, st, log); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "redaction changed") {
		t.Errorf("second run changed a flag again:\n%s", logs.String())
	}

	// An empty policy, which is what config gives today, turns it back off.
	if err := applyRedaction(ctx, []config.Account{alex}, nil, st, log); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.CalendarByID(ctx, cals["Work"].ID); got.Redact {
		t.Error("an empty policy left Work redacted")
	}
}

func TestRedactionPolicyRedacts(t *testing.T) {
	p := redactionPolicy{"g": {"Work", "id-2"}}
	if !p.redacts("g", "id-1", "Work") || !p.redacts("g", "id-2", "Other") {
		t.Error("policy misses a listed calendar")
	}
	if p.redacts("g", "id-3", "work") || p.redacts("other", "id-1", "Work") {
		t.Error("policy redacts an unlisted calendar")
	}
}
