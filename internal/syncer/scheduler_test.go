package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/normalize"
	"github.com/bhaskell/Concordia/internal/provider"
	"github.com/bhaskell/Concordia/internal/store"
)

// countingProvider returns one changed event on the first call, then empty
// deltas, and counts calls.
type countingProvider struct {
	calls atomic.Int64
	body  string
}

func (p *countingProvider) Sync(context.Context, model.Calendar, string) (provider.Delta, string, error) {
	n := p.calls.Add(1)
	if n == 1 {
		return provider.Delta{Changed: []provider.RawEvent{changed("e1", p.body)}}, "TOKEN1", nil
	}
	return provider.Delta{}, "TOKEN1", nil
}

// failingProvider always errors.
type failingProvider struct{ calls atomic.Int64 }

func (p *failingProvider) Sync(context.Context, model.Calendar, string) (provider.Delta, string, error) {
	p.calls.Add(1)
	return provider.Delta{}, "", errors.New("boom")
}

func schedulerFixture(t *testing.T) (*store.Store, model.Account, model.Calendar) {
	t.Helper()
	s := openStore(t)
	ctx := context.Background()
	acct, err := s.UpsertAccount(ctx, model.Account{
		Person: "brandon", Provider: model.ProviderGoogle,
		DisplayName: "Gmail", CredentialRef: "gmail", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cal, err := s.UpsertCalendar(ctx, model.Calendar{
		AccountID: acct.ID, RemoteID: "primary", DisplayName: "Primary", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, acct, cal
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestSchedulerSyncsCalendar(t *testing.T) {
	s, _, cal := schedulerFixture(t)
	p := &countingProvider{body: oneShot}

	sc := &Scheduler{
		Store:      s,
		Provider:   func(context.Context, model.Account) (provider.Provider, error) { return p, nil },
		Normalize:  normalize.Event,
		WindowBack: 60 * 24 * time.Hour,
		WindowFwd:  400 * 24 * time.Hour,
		Config:     SchedulerConfig{Interval: 15 * time.Millisecond, Jitter: -1, Rescan: time.Hour},
		Log:        discardLog(),
		Now:        func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) },
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sc.Run(ctx) }()

	waitUntil(t, 2*time.Second, func() bool {
		n, _ := s.CountOccurrences(context.Background(), cal.ID)
		return n > 0
	})

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The sync token was persisted, so a restart resumes incrementally.
	got, _ := s.CalendarByID(context.Background(), cal.ID)
	if got.SyncToken != "TOKEN1" {
		t.Errorf("sync token = %q, want TOKEN1", got.SyncToken)
	}
	if got.LastError != "" {
		t.Errorf("last_error = %q, want empty", got.LastError)
	}
}

func TestSchedulerBacksOffAndMarksDegraded(t *testing.T) {
	s, acct, cal := schedulerFixture(t)
	p := &failingProvider{}

	sc := &Scheduler{
		Store:     s,
		Provider:  func(context.Context, model.Account) (provider.Provider, error) { return p, nil },
		Normalize: normalize.Event,
		Config: SchedulerConfig{
			Interval:      5 * time.Millisecond,
			Jitter:        -1,
			MaxBackoff:    40 * time.Millisecond,
			DegradedAfter: 3,
			Rescan:        time.Hour,
		},
		Log: discardLog(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sc.Run(ctx) }()

	waitUntil(t, 2*time.Second, func() bool {
		c, _ := s.CalendarByID(context.Background(), cal.ID)
		return c.LastError != ""
	})

	// Let it run a little to accumulate failures under backoff.
	time.Sleep(200 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	c, _ := s.CalendarByID(context.Background(), cal.ID)
	if c.LastError == "" {
		t.Error("failing calendar has no last_error")
	}
	// Backoff bounds the retries: without it, a 5ms interval over ~200ms would
	// be ~40 calls; with the 40ms cap it should be well under 20.
	if n := p.calls.Load(); n < 2 || n > 25 {
		t.Errorf("provider called %d times, want a backed-off handful", n)
	}
	_ = acct
}

func TestSchedulerPicksUpNewCalendarOnRescan(t *testing.T) {
	s, acct, _ := schedulerFixture(t)
	p := &countingProvider{body: oneShot}

	sc := &Scheduler{
		Store:      s,
		Provider:   func(context.Context, model.Account) (provider.Provider, error) { return p, nil },
		Normalize:  normalize.Event,
		WindowBack: 60 * 24 * time.Hour,
		WindowFwd:  400 * 24 * time.Hour,
		Config:     SchedulerConfig{Interval: 10 * time.Millisecond, Jitter: -1, Rescan: 20 * time.Millisecond},
		Log:        discardLog(),
		Now:        func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sc.Run(ctx) }()

	// Add a calendar after the scheduler is already running.
	time.Sleep(30 * time.Millisecond)
	cal2, err := s.UpsertCalendar(context.Background(), model.Calendar{
		AccountID: acct.ID, RemoteID: "family", DisplayName: "Family", Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 2*time.Second, func() bool {
		c, _ := s.CalendarByID(context.Background(), cal2.ID)
		return c.SyncToken != ""
	})

	cancel()
	<-done
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(3 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestBackoffCurve(t *testing.T) {
	base := time.Second
	max := 20 * time.Second
	tests := []struct {
		failures int
		want     time.Duration
	}{
		{1, time.Second}, {2, 2 * time.Second}, {3, 4 * time.Second},
		{4, 8 * time.Second}, {5, 16 * time.Second}, {6, max}, {10, max},
	}
	for _, tt := range tests {
		if got := backoff(base, max, tt.failures); got != tt.want {
			t.Errorf("backoff(f=%d) = %v, want %v", tt.failures, got, tt.want)
		}
	}
}

// leakyProvider fails the way net/http does, with the request URL (and its
// sync token) in the error text.
type leakyProvider struct{}

func (leakyProvider) Sync(context.Context, model.Calendar, string) (provider.Delta, string, error) {
	return provider.Delta{}, "", errors.New(`Get "https://www.googleapis.com/calendar/v3/calendars/primary/events?syncToken=LEAKME": EOF`)
}

func TestSchedulerScrubsStoredError(t *testing.T) {
	s, _, cal := schedulerFixture(t)

	sc := &Scheduler{
		Store:     s,
		Provider:  func(context.Context, model.Account) (provider.Provider, error) { return leakyProvider{}, nil },
		Normalize: normalize.Event,
		Config:    SchedulerConfig{Interval: 5 * time.Millisecond, Jitter: -1, Rescan: time.Hour},
		Log:       discardLog(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sc.Run(ctx) }()

	waitUntil(t, 2*time.Second, func() bool {
		c, _ := s.CalendarByID(context.Background(), cal.ID)
		return c.LastError != ""
	})
	cancel()
	<-done

	c, _ := s.CalendarByID(context.Background(), cal.ID)
	if strings.Contains(c.LastError, "LEAKME") || strings.Contains(c.LastError, "syncToken") {
		t.Errorf("last_error leaked the sync token: %q", c.LastError)
	}
}

// A provider is shared across an account's calendars, so the context it is
// built with must not die when the calendar that first built it is disabled.
func TestSchedulerProviderContextOutlivesCalendar(t *testing.T) {
	s, acct, cal := schedulerFixture(t)
	p := &countingProvider{body: oneShot}

	var mu sync.Mutex
	var built context.Context
	sc := &Scheduler{
		Store: s,
		Provider: func(ctx context.Context, _ model.Account) (provider.Provider, error) {
			mu.Lock()
			defer mu.Unlock()
			built = ctx
			return p, nil
		},
		Normalize:  normalize.Event,
		WindowBack: 60 * 24 * time.Hour,
		WindowFwd:  400 * 24 * time.Hour,
		Config:     SchedulerConfig{Interval: 5 * time.Millisecond, Jitter: -1, Rescan: 10 * time.Millisecond},
		Log:        discardLog(),
		Now:        func() time.Time { return time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC) },
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sc.Run(ctx) }()

	waitUntil(t, 2*time.Second, func() bool { return p.calls.Load() > 0 })

	cal.Enabled = false
	if _, err := s.UpsertCalendar(context.Background(), cal); err != nil {
		t.Fatal(err)
	}
	// Give the supervisor several rescans to stop the calendar's loop.
	time.Sleep(60 * time.Millisecond)

	mu.Lock()
	err := built.Err()
	mu.Unlock()
	if err != nil {
		t.Errorf("provider context cancelled with its first calendar: %v", err)
	}

	cancel()
	<-done
	_ = acct
}

// authProvider rejects credentials until fixed is set, like a revoked refresh
// token replaced by a later "concordiad auth".
type authProvider struct{ fixed *atomic.Bool }

func (p authProvider) Sync(context.Context, model.Calendar, string) (provider.Delta, string, error) {
	if !p.fixed.Load() {
		return provider.Delta{}, "", fmt.Errorf("google: events.list: %w", provider.ErrUnauthorized)
	}
	return provider.Delta{}, "TOKEN1", nil
}

func TestSchedulerRebuildsProviderAfterAuthFailure(t *testing.T) {
	s, _, cal := schedulerFixture(t)

	// Each build snapshots the "token file" at that moment, as auth.TokenSource
	// does, so only a rebuild sees the re-authorized credentials.
	var onDisk atomic.Bool
	var builds atomic.Int64
	sc := &Scheduler{
		Store: s,
		Provider: func(context.Context, model.Account) (provider.Provider, error) {
			builds.Add(1)
			snap := &atomic.Bool{}
			snap.Store(onDisk.Load())
			return authProvider{fixed: snap}, nil
		},
		Normalize: normalize.Event,
		Config:    SchedulerConfig{Interval: 5 * time.Millisecond, Jitter: -1, MaxBackoff: 10 * time.Millisecond, Rescan: time.Hour},
		Log:       discardLog(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sc.Run(ctx) }()

	waitUntil(t, 2*time.Second, func() bool {
		c, _ := s.CalendarByID(context.Background(), cal.ID)
		return c.LastError != ""
	})
	onDisk.Store(true) // the user re-runs "concordiad auth"

	waitUntil(t, 2*time.Second, func() bool {
		c, _ := s.CalendarByID(context.Background(), cal.ID)
		return c.SyncToken == "TOKEN1" && c.LastError == ""
	})
	cancel()
	<-done

	if builds.Load() < 2 {
		t.Errorf("provider built %d times, want a rebuild after the auth failure", builds.Load())
	}
}

// throttledProvider reports a Retry-After on the first call for any calendar
// and records when each later call happens.
type throttledProvider struct {
	mu        sync.Mutex
	throttled bool
	retry     time.Duration
	calls     map[string][]time.Time
}

func (p *throttledProvider) Sync(_ context.Context, cal model.Calendar, _ string) (provider.Delta, string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls[cal.RemoteID] = append(p.calls[cal.RemoteID], time.Now())
	if !p.throttled {
		p.throttled = true
		return provider.Delta{}, "", fmt.Errorf("graph: %w", &provider.ThrottledError{RetryAfter: p.retry})
	}
	return provider.Delta{}, "TOKEN1", nil
}

func TestSchedulerHonorsRetryAfterAcrossAccount(t *testing.T) {
	s, acct, _ := schedulerFixture(t)
	if _, err := s.UpsertCalendar(context.Background(), model.Calendar{
		AccountID: acct.ID, RemoteID: "family", DisplayName: "Family", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	const retry = 150 * time.Millisecond
	p := &throttledProvider{retry: retry, calls: map[string][]time.Time{}}
	sc := &Scheduler{
		Store:     s,
		Provider:  func(context.Context, model.Account) (provider.Provider, error) { return p, nil },
		Normalize: normalize.Event,
		// Backoff and interval are far shorter than Retry-After, so only the
		// hold can explain a gap of retry or more.
		Config: SchedulerConfig{Interval: 5 * time.Millisecond, Jitter: -1, MaxBackoff: 5 * time.Millisecond, Rescan: time.Hour},
		Log:    discardLog(),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sc.Run(ctx) }()

	time.Sleep(3 * retry)
	cancel()
	<-done

	p.mu.Lock()
	defer p.mu.Unlock()
	var first time.Time
	for _, ts := range p.calls {
		if first.IsZero() || ts[0].Before(first) {
			first = ts[0]
		}
	}
	// A sibling's request already in flight when the throttle lands cannot be
	// recalled; the property is that no sync starts afterwards inside the hold.
	const inFlight = 20 * time.Millisecond
	for cal, ts := range p.calls {
		for _, at := range ts {
			if gap := at.Sub(first); gap > inFlight && gap < retry {
				t.Errorf("calendar %s synced %v after the throttle, before Retry-After %v", cal, at.Sub(first), retry)
			}
		}
	}
	if len(p.calls) != 2 {
		t.Errorf("calls for %d calendars, want 2 (both resume after the hold)", len(p.calls))
	}
}
