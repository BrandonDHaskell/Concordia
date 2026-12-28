package syncer

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
)

// listingProvider serves a settable calendar listing.
type listingProvider struct {
	countingProvider
	mu     sync.Mutex
	listed []model.Calendar
}

func (p *listingProvider) set(cals ...model.Calendar) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listed = cals
}

func (p *listingProvider) Calendars(context.Context) ([]model.Calendar, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]model.Calendar(nil), p.listed...), nil
}

func TestDiscoverReconcilesCalendars(t *testing.T) {
	s, _, primary := schedulerFixture(t) // account "gmail" with calendar "primary"
	ctx := context.Background()
	p := &listingProvider{}
	var listedSeen int
	sc := &Scheduler{
		Store:    s,
		Provider: func(context.Context, model.Account) (provider.Provider, error) { return p, nil },
		Log:      discardLog(),
		// Config includes every calendar whose name starts with "Shared".
		Includes: func(_ model.Account, c model.Calendar) bool { return strings.HasPrefix(c.DisplayName, "Shared") },
		Listed:   func(_ model.Account, listed []model.Calendar) { listedSeen = len(listed) },
	}
	byRemote := func() map[string]model.Calendar {
		t.Helper()
		cals, err := s.Calendars(ctx, primary.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]model.Calendar{}
		for _, c := range cals {
			m[c.RemoteID] = c
		}
		return m
	}
	inTx := func(fn func(*sql.Tx) error) {
		t.Helper()
		if err := s.WithTx(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}

	// Primary has an event but is not included: its data is deleted. A new
	// included calendar shows up without re-running auth; a new one that is
	// not included is never stored.
	inTx(func(tx *sql.Tx) error {
		_, err := s.UpsertEvent(ctx, tx, model.Event{CalendarID: primary.ID, RemoteID: "e", UID: "e", Summary: "Plaintext"})
		return err
	})
	p.set(
		model.Calendar{RemoteID: "primary", DisplayName: "Primary"},
		model.Calendar{RemoteID: "s", DisplayName: "Shared family"},
		model.Calendar{RemoteID: "x", DisplayName: "Private"},
	)
	sc.discover(ctx)
	got := byRemote()
	if c, ok := got["s"]; !ok || !c.Enabled {
		t.Fatalf("included calendar = %+v (found %v), want stored and enabled", c, ok)
	}
	if _, ok := got["x"]; ok {
		t.Error("a calendar config does not include was stored")
	}
	if c := got["primary"]; c.Enabled {
		t.Errorf("unincluded calendar still enabled: %+v", c)
	}
	if got := storedSummaries(t, s, ctx, primary.ID); len(got) != 0 {
		t.Errorf("unincluded calendar's events = %q, want deleted", got)
	}
	if listedSeen != 3 {
		t.Errorf("Listed saw %d calendars, want the full listing of 3", listedSeen)
	}

	// Renamed so config now includes it: re-enabled, with no token.
	p.set(model.Calendar{RemoteID: "primary", DisplayName: "Shared plans"}, model.Calendar{RemoteID: "s", DisplayName: "Shared family"})
	sc.discover(ctx)
	if c := byRemote()["primary"]; !c.Enabled || c.SyncToken != "" {
		t.Errorf("renamed calendar = %+v, want enabled with no token", c)
	}

	// A calendar the provider stops listing is disabled, so its loop stops.
	p.set(model.Calendar{RemoteID: "s", DisplayName: "Shared family"})
	sc.discover(ctx)
	if c := byRemote()["primary"]; c.Enabled {
		t.Errorf("unlisted calendar still enabled: %+v", c)
	}
	enabled, _ := s.EnabledCalendars(ctx)
	if len(enabled) != 1 || enabled[0].RemoteID != "s" {
		t.Errorf("sync worklist = %+v, want only s", enabled)
	}
}

func TestDiscoverKeepsRedactionInStep(t *testing.T) {
	s, _, primary := schedulerFixture(t) // account "gmail" with calendar "primary"
	ctx := context.Background()
	p := &listingProvider{}
	sc := &Scheduler{
		Store:    s,
		Provider: func(context.Context, model.Account) (provider.Provider, error) { return p, nil },
		Log:      discardLog(),
		// Config redacts any calendar whose name starts with "Secret".
		Redacts: func(_ model.Account, c model.Calendar) bool { return strings.HasPrefix(c.DisplayName, "Secret") },
	}
	byRemote := func() map[string]model.Calendar {
		t.Helper()
		cals, err := s.Calendars(ctx, primary.AccountID)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]model.Calendar{}
		for _, c := range cals {
			m[c.RemoteID] = c
		}
		return m
	}

	// A new calendar shows up without re-running auth, redacted from the start.
	p.set(model.Calendar{RemoteID: "primary", DisplayName: "Primary"}, model.Calendar{RemoteID: "s", DisplayName: "Secret"})
	sc.discover(ctx)
	got := byRemote()
	if c, ok := got["s"]; !ok || !c.Redact || !c.Enabled {
		t.Fatalf("new calendar = %+v (found %v), want enabled and redacted", c, ok)
	}

	// Seed an event on primary, then rename primary so config now redacts it:
	// discovery scrubs it.
	inTx := func(fn func(*sql.Tx) error) {
		t.Helper()
		if err := s.WithTx(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	inTx(func(tx *sql.Tx) error {
		_, err := s.UpsertEvent(ctx, tx, model.Event{CalendarID: primary.ID, RemoteID: "e", UID: "e", Summary: "Plaintext"})
		return err
	})
	p.set(model.Calendar{RemoteID: "primary", DisplayName: "Secret plans"}, model.Calendar{RemoteID: "s", DisplayName: "Secret"})
	sc.discover(ctx)
	if c := byRemote()["primary"]; !c.Redact {
		t.Errorf("renamed calendar not redacted: %+v", c)
	}
	if got := storedSummaries(t, s, ctx, primary.ID); len(got) != 1 || got[0] != model.RedactedSummary {
		t.Errorf("renamed calendar's events = %q, want scrubbed", got)
	}

	// A calendar the provider stops listing is disabled, so its loop stops.
	p.set(model.Calendar{RemoteID: "s", DisplayName: "Secret"})
	sc.discover(ctx)
	if c := byRemote()["primary"]; c.Enabled {
		t.Errorf("unlisted calendar still enabled: %+v", c)
	}
	enabled, _ := s.EnabledCalendars(ctx)
	if len(enabled) != 1 || enabled[0].RemoteID != "s" {
		t.Errorf("sync worklist = %+v, want only s", enabled)
	}
}
