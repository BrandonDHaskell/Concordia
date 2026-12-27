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

// excludingProvider stops config from including the calendar while the sync
// is fetching, as discovery or "concordiad auth" in another process would,
// then returns an event anyway.
type excludingProvider struct {
	store *store.Store
}

func (p excludingProvider) Sync(ctx context.Context, cal model.Calendar, _ string) (provider.Delta, string, error) {
	if _, err := p.store.PurgeExcludedCalendars(ctx, cal.AccountID, func(model.Calendar) bool { return false }); err != nil {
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

func TestCalendarWritesNothingWhenExcludedMidSync(t *testing.T) {
	sy, ctx, cal := newSyncer(t)
	_, err := sy.Calendar(ctx, excludingProvider{sy.Store}, normalize.Event, cal, model.ProviderGoogle, "alex")
	if !errors.Is(err, ErrCalendarExcluded) {
		t.Fatalf("err = %v, want ErrCalendarExcluded", err)
	}
	if got := storedSummaries(t, sy.Store, ctx, cal.ID); len(got) != 0 {
		t.Fatalf("stored %q after the calendar stopped being included", got)
	}
	if c, _ := sy.Store.CalendarByID(ctx, cal.ID); c.SyncToken != "" {
		t.Errorf("token %q written for an excluded calendar", c.SyncToken)
	}
}
