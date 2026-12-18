package syncer

import (
	"context"
	"errors"
	"testing"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/normalize"
	"github.com/bhaskell/Concordia/internal/provider"
	"github.com/bhaskell/Concordia/internal/store"
)

// redactingProvider turns redaction on for the calendar while the sync is
// fetching, as "concordiad auth" in another process or discovery would, then
// returns an event in plaintext.
type redactingProvider struct {
	store *store.Store
}

func (p redactingProvider) Sync(ctx context.Context, cal model.Calendar, _ string) (provider.Delta, string, error) {
	if _, err := p.store.SetCalendarRedact(ctx, cal.ID, true); err != nil {
		return provider.Delta{}, "", err
	}
	return provider.Delta{Changed: []provider.RawEvent{changed("d1", oneShot)}}, "SYNC1", nil
}

func storedSummaries(t *testing.T, s *store.Store, ctx context.Context, calID int64) []string {
	t.Helper()
	rows, err := s.DB().QueryContext(ctx, `SELECT COALESCE(summary, '') FROM events WHERE calendar_id = ?`, calID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func TestCalendarAbortsWhenRedactionTurnsOnMidSync(t *testing.T) {
	sy, ctx, cal := newSyncer(t) // cal.Redact is false
	_, err := sy.Calendar(ctx, redactingProvider{sy.Store}, normalize.Event, cal, model.ProviderGoogle, "brandon")
	if !errors.Is(err, ErrRedactionChanged) {
		t.Fatalf("err = %v, want ErrRedactionChanged", err)
	}
	if got := storedSummaries(t, sy.Store, ctx, cal.ID); len(got) != 0 {
		t.Fatalf("stored %q after redaction turned on", got)
	}

	// The retry reloads the calendar and normalizes under the new policy.
	cal, _ = sy.Store.CalendarByID(ctx, cal.ID)
	p := &scriptedProvider{steps: []step{{delta: provider.Delta{Changed: []provider.RawEvent{changed("d1", oneShot)}}, token: "SYNC1"}}}
	if _, err := sy.Calendar(ctx, p, normalize.Event, cal, model.ProviderGoogle, "brandon"); err != nil {
		t.Fatal(err)
	}
	if got := storedSummaries(t, sy.Store, ctx, cal.ID); len(got) != 1 || got[0] != model.RedactedSummary {
		t.Errorf("stored %q, want one %q", got, model.RedactedSummary)
	}
}
