package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/provider"
	"github.com/bhaskell/Concordia/internal/rules"
	"github.com/bhaskell/Concordia/internal/store"
)

// ProviderFunc builds a provider for an account. The caller (cmd) wires in the
// OAuth plumbing so this package stays free of config and oauth deps.
type ProviderFunc func(ctx context.Context, acct model.Account) (provider.Provider, error)

// SchedulerConfig tunes the scheduler. Zero fields take defaults.
type SchedulerConfig struct {
	Interval      time.Duration // base poll interval per calendar (default 30s)
	Jitter        time.Duration // random spread added to each wait (default 10s)
	MaxBackoff    time.Duration // cap on exponential backoff (default 15m)
	DegradedAfter int           // consecutive failures before "degraded" (default 5)
	Rescan        time.Duration // how often to re-list calendars (default 5m)
	FullResync    time.Duration // how often to re-fetch the whole window (default 24h)
}

func (c SchedulerConfig) withDefaults() SchedulerConfig {
	if c.Interval <= 0 {
		c.Interval = 30 * time.Second
	}
	if c.Jitter < 0 {
		c.Jitter = 0
	} else if c.Jitter == 0 {
		c.Jitter = 10 * time.Second
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = 15 * time.Minute
	}
	if c.DegradedAfter <= 0 {
		c.DegradedAfter = 5
	}
	if c.Rescan <= 0 {
		c.Rescan = 5 * time.Minute
	}
	if c.FullResync <= 0 {
		c.FullResync = 24 * time.Hour
	}
	return c
}

// Scheduler polls every enabled calendar on its own jittered interval, backing
// off on failure and recording a persistent error (which the web view shows)
// once a calendar keeps failing.
type Scheduler struct {
	Store      *store.Store
	Provider   ProviderFunc
	Normalize  Normalizer
	Rules      *rules.Engine
	WindowBack time.Duration
	WindowFwd  time.Duration
	Config     SchedulerConfig
	Log        *slog.Logger
	// Metrics receives sync outcomes. Nil records nothing.
	Metrics Recorder
	// Now overrides the clock for the rolling window, for tests.
	Now func() time.Time

	provCache sync.Map // account id -> provider.Provider

	holdMu sync.Mutex
	holds  map[int64]time.Time // account id -> no sync before this (throttling)
}

// Run supervises one goroutine per enabled calendar, re-listing periodically to
// pick up newly authorized accounts and drop disabled ones. It returns when ctx
// is cancelled, after all loops have stopped.
func (sc *Scheduler) Run(ctx context.Context) error {
	cfg := sc.Config.withDefaults()
	log := sc.log()

	var wg sync.WaitGroup
	running := make(map[int64]context.CancelFunc)

	reconcile := func() {
		cals, err := sc.Store.EnabledCalendars(ctx)
		if err != nil {
			log.Warn("scheduler: listing calendars", "err", err)
			return
		}
		accts, err := sc.Store.EnabledAccounts(ctx)
		if err != nil {
			log.Warn("scheduler: listing accounts", "err", err)
			return
		}

		want := make(map[int64]bool, len(cals))
		for _, cal := range cals {
			want[cal.ID] = true
			if _, ok := running[cal.ID]; ok {
				continue
			}
			acct, ok := accts[cal.AccountID]
			if !ok {
				continue
			}
			cctx, cancel := context.WithCancel(ctx)
			running[cal.ID] = cancel
			wg.Add(1)
			go func(cal model.Calendar, acct model.Account) {
				defer wg.Done()
				sc.calendarLoop(cctx, ctx, cfg, cal, acct)
			}(cal, acct)
		}
		for id, cancel := range running {
			if !want[id] {
				cancel()
				delete(running, id)
			}
		}
	}

	reconcile()
	log.Info("scheduler started", "calendars", len(running), "interval", cfg.Interval.String())

	t := time.NewTicker(cfg.Rescan)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			for _, cancel := range running {
				cancel()
			}
			wg.Wait()
			log.Info("scheduler stopped")
			return nil
		case <-t.C:
			reconcile()
		}
	}
}

// calendarLoop polls one calendar until ctx is cancelled. Its first sync, and
// one every cfg.FullResync after that, is a full sync of the current window:
// deltas only carry changed events, so without it unchanged recurring series
// stop at the old window edge and Graph's delta range stays where the first
// token pinned it. The schedule lives in memory, so a restart starts with a
// full sync, which is cheap. provCtx is the
// scheduler's own context: a provider is shared by every calendar of its
// account, and oauth2 uses its construction context for token refreshes, so it
// must outlive any single calendar's loop.
func (sc *Scheduler) calendarLoop(ctx, provCtx context.Context, cfg SchedulerConfig, cal model.Calendar, acct model.Account) {
	log := sc.log().With("calendar_id", cal.RemoteID, "account", acct.DisplayName)
	delay := jitter(cfg.Jitter) // initial spread so N calendars do not fire together
	failures := 0
	var fullDue time.Time // zero: the first sync is full

	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if wait := sc.holdRemaining(acct.ID); wait > 0 {
			delay = wait + jitter(cfg.Jitter)
			continue
		}

		full := !time.Now().Before(fullDue)
		started := time.Now()
		res, err := sc.syncOnce(ctx, provCtx, cal.ID, acct, full)
		report := SyncReport{
			Calendar: cal, Account: acct, Full: full,
			OK: err == nil, Duration: time.Since(started), Result: res,
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, ErrRedactionChanged) {
				// Not a failure: the calendar changed under the sync. Retry
				// soon with the calendar reloaded.
				log.Info("calendar redaction changed during sync, retrying")
				delay = jitter(cfg.Jitter)
				continue
			}
			failures++
			report.Failures = failures
			report.Degraded = failures >= cfg.DegradedAfter
			sc.recorder().RecordSync(report)
			msg := ScrubError(err)
			_ = sc.Store.SetCalendarError(ctx, cal.ID, msg)
			delay = backoff(cfg.Interval, cfg.MaxBackoff, failures) + jitter(cfg.Jitter)
			var te *provider.ThrottledError
			if errors.As(err, &te) {
				// The provider asked for a minimum wait. Respect it for every
				// calendar on the account, since throttling is per mailbox.
				sc.hold(acct.ID, te.RetryAfter)
				sc.recorder().RecordHold(acct, te.RetryAfter)
				delay = max(delay, te.RetryAfter)
			}
			if failures == cfg.DegradedAfter {
				log.Error("calendar degraded", "failures", failures, "err", msg, "retry_in", delay.String())
			} else {
				log.Warn("calendar sync failed", "failures", failures, "err", msg, "retry_in", delay.String())
			}
			continue
		}
		if failures > 0 {
			log.Info("calendar recovered", "after_failures", failures)
		}
		failures = 0
		sc.recorder().RecordSync(report)
		if full {
			// Only a successful full sync reschedules; a failed one stays due.
			fullDue = time.Now().Add(cfg.FullResync)
			log.Info("calendar window resynced", "events", res.Changed,
				"reconciled_away", res.Deleted, "occurrences", res.Occurrences)
		} else if n := res.Changed + res.Deleted; n > 0 {
			log.Info("calendar changes applied", "count", n)
		}
		delay = cfg.Interval + jitter(cfg.Jitter)
	}
}

// syncOnce runs one sync of a calendar. full discards the stored token so the
// provider re-fetches the whole current window; the new token is still written
// in the same transaction as the data.
func (sc *Scheduler) syncOnce(ctx, provCtx context.Context, calID int64, acct model.Account, full bool) (Result, error) {
	cal, err := sc.Store.CalendarByID(ctx, calID)
	if err != nil {
		return Result{}, err
	}
	if full {
		cal.SyncToken = ""
	}

	prov, err := sc.provider(provCtx, acct)
	if err != nil {
		return Result{}, fmt.Errorf("provider: %w", err)
	}

	sy := &Syncer{
		Store:  sc.Store,
		Window: model.NewWindow(sc.clock(), sc.WindowBack, sc.WindowFwd),
		Rules:  sc.Rules,
		Log:    sc.Log,
	}
	res, err := sy.Calendar(ctx, prov, sc.Normalize, cal, acct.Provider, acct.Person)
	if err != nil {
		if errors.Is(err, provider.ErrUnauthorized) {
			// The cached provider holds the rejected token in memory. Drop it
			// so the next attempt reloads from disk and picks up a re-run of
			// "concordiad auth" without a restart. CompareAndDelete leaves a
			// provider a sibling calendar has already rebuilt alone.
			sc.provCache.CompareAndDelete(acct.ID, prov)
		}
		return Result{}, err
	}
	return res, nil
}

func (sc *Scheduler) provider(ctx context.Context, acct model.Account) (provider.Provider, error) {
	if p, ok := sc.provCache.Load(acct.ID); ok {
		return p.(provider.Provider), nil
	}
	p, err := sc.Provider(ctx, acct)
	if err != nil {
		return nil, err
	}
	actual, _ := sc.provCache.LoadOrStore(acct.ID, p)
	return actual.(provider.Provider), nil
}

// hold blocks syncs for an account until at least d from now. An existing
// later hold is kept.
func (sc *Scheduler) hold(acctID int64, d time.Duration) {
	until := time.Now().Add(d)
	sc.holdMu.Lock()
	defer sc.holdMu.Unlock()
	if sc.holds == nil {
		sc.holds = make(map[int64]time.Time)
	}
	if until.After(sc.holds[acctID]) {
		sc.holds[acctID] = until
	}
}

// holdRemaining reports how long the account must still wait, or 0.
func (sc *Scheduler) holdRemaining(acctID int64) time.Duration {
	sc.holdMu.Lock()
	defer sc.holdMu.Unlock()
	return max(time.Until(sc.holds[acctID]), 0)
}

// backoff returns base * 2^(failures-1), capped at max.
func backoff(base, max time.Duration, failures int) time.Duration {
	d := base
	for i := 1; i < failures; i++ {
		if d >= max {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

func jitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(max)))
}

func (sc *Scheduler) clock() time.Time {
	if sc.Now != nil {
		return sc.Now()
	}
	return time.Now()
}

func (sc *Scheduler) recorder() Recorder {
	if sc.Metrics != nil {
		return sc.Metrics
	}
	return nopRecorder{}
}

func (sc *Scheduler) log() *slog.Logger {
	if sc.Log != nil {
		return sc.Log
	}
	return slog.Default()
}
