// Package syncer runs one calendar through the pipeline: provider delta,
// normalize, persist, expand. It performs the writes of one sync in a single
// transaction so the new sync token lands with the data it describes
// (invariant 9). Scheduler drives it on a timer.
package syncer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/bhaskell/Concordia/internal/expand"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/normalize"
	"github.com/bhaskell/Concordia/internal/provider"
	"github.com/bhaskell/Concordia/internal/rules"
	"github.com/bhaskell/Concordia/internal/store"
)

// ErrCalendarExcluded reports that the calendar, or its account, stopped being
// synced while the sync was fetching: config no longer includes it and its
// stored events were deleted. Nothing is written. The caller stops syncing it.
var ErrCalendarExcluded = errors.New("syncer: calendar no longer included")

// ErrRedactionChanged reports that the calendar's redact flag changed while the
// sync was fetching, so its events were normalized under the wrong policy.
// Nothing is written; the caller retries with the calendar reloaded.
var ErrRedactionChanged = errors.New("syncer: calendar redaction changed during sync")

// Normalizer turns a raw provider event into model.Events. A CalDAV resource
// yields a recurring master plus its overrides, all with the raw event's
// RemoteID; Google and Graph yield one. normalize.Event satisfies it.
type Normalizer func(providerKind string, raw provider.RawEvent, cal model.Calendar) ([]model.Event, error)

// Result summarizes one calendar sync.
type Result struct {
	Changed     int
	Deleted     int
	Occurrences int
	// Skipped counts events that could not be normalized plus series that
	// could not be expanded. They are logged and left out so the rest of the
	// calendar still syncs and the token still advances.
	Skipped int
	// Purged counts tombstones older than the window removed by a full sync.
	Purged     int
	FullResync bool
	NextToken  string
}

// Syncer holds the pieces shared across calendars.
type Syncer struct {
	Store  *store.Store
	Window model.Window
	// Rules is the materialization rule engine. Nil means no rules (source
	// labels still become tags).
	Rules *rules.Engine
	Log   *slog.Logger
}

// Calendar syncs one calendar. providerKind selects the normalizer path; owner
// is stamped on every occurrence. On a provider error nothing is written and
// the caller should record it with store.SetCalendarError.
//
// One malformed event does not fail the sync. If the token stayed put, the
// provider would return the same event every time and the calendar would never
// sync again. An event that fails to normalize keeps its last stored version.
// A series that fails to expand loses its occurrences, since occurrences
// follow from the stored events (invariant 6). Both are counted in
// Result.Skipped and logged. Either can recover when the event next changes
// upstream, or at the next full sync if the fault was in Concordia.
//
// A sync that starts from an empty cal.SyncToken is a full sync: the provider
// returns everything in the current window, so it is reconciled like a 410
// resync (stored events absent from it are tombstoned) and every series is
// re-expanded. Clearing the token is how a caller slides the window forward.
func (s *Syncer) Calendar(ctx context.Context, p provider.Provider, norm Normalizer, cal model.Calendar, providerKind, owner string) (Result, error) {
	log := s.log().With("calendar_id", cal.RemoteID)

	delta, next, err := p.Sync(ctx, cal, cal.SyncToken)
	if err != nil {
		return Result{}, fmt.Errorf("syncer: provider sync: %w", err)
	}

	normalized := make([]model.Event, 0, len(delta.Changed))
	touched := make(map[string]struct{})
	unparsed := make(map[string]struct{})
	for _, rawEv := range delta.Changed {
		evs, err := norm(providerKind, rawEv, cal)
		if err != nil {
			log.Warn("skipping event that failed to normalize", "remote_id", rawEv.RemoteID, "err", err)
			unparsed[rawEv.RemoteID] = struct{}{}
			continue
		}
		for _, ev := range evs {
			ev.CalendarID = cal.ID
			normalized = append(normalized, ev)
			touched[ev.UID] = struct{}{}
		}
	}

	res := Result{
		Changed:    len(normalized),
		Deleted:    len(delta.Deleted),
		Skipped:    len(unparsed),
		FullResync: delta.FullResync || cal.SyncToken == "",
		NextToken:  next,
	}

	err = s.Store.WithTx(ctx, func(tx *sql.Tx) error {
		// cal was loaded before the provider call, and config may have stopped
		// including it since (discovery, or "concordiad auth" in another
		// process), deleting what was stored. Writing now would put its events
		// back (invariant 8). The transaction holds the write lock, so this
		// cannot change before commit.
		ok, err := s.Store.CalendarSyncable(ctx, tx, cal.ID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrCalendarExcluded
		}
		// Likewise redaction may have been turned on since, scrubbing what
		// was stored; writing events normalized without it would put
		// plaintext back.
		redact, err := s.Store.CalendarRedact(ctx, tx, cal.ID)
		if err != nil {
			return err
		}
		if redact != cal.Redact {
			return ErrRedactionChanged
		}

		// wrote tracks whether stored events changed. An empty delta only
		// records the token and time and must not wake the web view.
		wrote := len(normalized) > 0
		for _, ev := range normalized {
			if _, err := s.Store.UpsertEvent(ctx, tx, ev); err != nil {
				return err
			}
		}

		pruned, err := s.pruneMissing(ctx, tx, cal.ID, normalized, unparsed, touched)
		if err != nil {
			return err
		}
		wrote = wrote || pruned

		for _, remoteID := range delta.Deleted {
			uids, err := s.Store.TombstoneEvent(ctx, tx, cal.ID, remoteID)
			if err != nil {
				return err
			}
			for _, uid := range uids {
				touched[uid] = struct{}{}
				wrote = true
			}
		}

		if res.FullResync {
			extra, err := s.reconcile(ctx, tx, cal.ID, normalized, unparsed, touched)
			if err != nil {
				return err
			}
			res.Deleted += extra
			wrote = wrote || extra > 0

			// A full sync is the daily housekeeping point: tombstones from
			// before the window can no longer matter.
			purged, err := s.Store.PurgeTombstones(ctx, tx, cal.ID, s.Window.Start)
			if err != nil {
				return err
			}
			res.Purged = purged
		}

		occCount, skippedSeries, err := s.reexpand(ctx, tx, cal, touched, owner)
		if err != nil {
			return err
		}
		res.Occurrences = occCount
		res.Skipped += skippedSeries

		if wrote {
			if err := s.Store.BumpChangeSeq(ctx, tx); err != nil {
				return err
			}
		}
		return s.Store.SetSyncToken(ctx, tx, cal.ID, next, time.Now())
	})
	if err != nil {
		return Result{}, fmt.Errorf("syncer: persisting %s: %w", cal.RemoteID, err)
	}

	log.Debug("calendar synced",
		"changed", res.Changed, "deleted", res.Deleted,
		"occurrences", res.Occurrences, "skipped", res.Skipped, "purged", res.Purged, "full", res.FullResync)
	return res, nil
}

// pruneMissing tombstones stored rows that share a remote id with a changed
// event but were not in it. A CalDAV resource arrives whole, so an override
// missing from it was removed upstream; for Google and Graph each remote id is
// one row and nothing is pruned. A remote id with any part that failed to
// normalize is left alone, so the stored version of that part survives.
func (s *Syncer) pruneMissing(ctx context.Context, tx *sql.Tx, calID int64, changed []model.Event, unparsed, touched map[string]struct{}) (bool, error) {
	byRemote := make(map[string][]model.Event)
	for _, ev := range changed {
		byRemote[ev.RemoteID] = append(byRemote[ev.RemoteID], ev)
	}
	pruned := false
	for remoteID, keep := range byRemote {
		if _, bad := unparsed[remoteID]; bad {
			continue
		}
		uids, err := s.Store.TombstoneMissing(ctx, tx, calID, remoteID, keep)
		if err != nil {
			return false, err
		}
		for _, uid := range uids {
			touched[uid] = struct{}{}
			pruned = true
		}
	}
	return pruned, nil
}

// reconcile tombstones live events absent from a full-resync payload. Events
// the provider did return but that failed to normalize (unparsed) still exist
// upstream, so they are kept.
func (s *Syncer) reconcile(ctx context.Context, tx *sql.Tx, calID int64, present []model.Event, unparsed, touched map[string]struct{}) (int, error) {
	live, err := s.Store.LiveEvents(ctx, tx, calID)
	if err != nil {
		return 0, err
	}
	keep := make(map[string]struct{}, len(present)+len(unparsed))
	for _, ev := range present {
		keep[ev.RemoteID] = struct{}{}
	}
	for remoteID := range unparsed {
		keep[remoteID] = struct{}{}
	}

	deleted := 0
	for remoteID := range live {
		if _, ok := keep[remoteID]; ok {
			continue
		}
		uids, err := s.Store.TombstoneEvent(ctx, tx, calID, remoteID)
		if err != nil {
			return 0, err
		}
		for _, uid := range uids {
			touched[uid] = struct{}{}
		}
		deleted++
	}
	return deleted, nil
}

// reexpand rebuilds occurrences for every touched series, then runs the rules
// pass (source-label tags, rule tags, exclusions, redactions) before writing.
// It returns the occurrences written and the number of series skipped because
// they could not be expanded.
func (s *Syncer) reexpand(ctx context.Context, tx *sql.Tx, cal model.Calendar, touched map[string]struct{}, owner string) (int, int, error) {
	if len(touched) == 0 {
		return 0, 0, nil
	}
	uids := make([]string, 0, len(touched))
	for uid := range touched {
		uids = append(uids, uid)
	}

	events, err := s.Store.EventsByUIDs(ctx, tx, cal.ID, uids)
	if err != nil {
		return 0, 0, err
	}
	sourceTags := make(map[int64][]string, len(events))
	for _, ev := range events {
		sourceTags[ev.ID] = ev.SourceTags
	}

	occs, skipped := expand.Expand(events, s.Window, owner)
	for _, se := range skipped {
		s.log().Warn("skipping series that failed to expand",
			"calendar_id", cal.RemoteID, "uid", se.UID, "err", se.Err)
	}

	byEvent := make(map[int64][]model.Occurrence, len(events))
	for _, o := range occs {
		tagged, keep := s.applyRules(cal.DisplayName, sourceTags[o.EventID], o)
		if !keep {
			continue
		}
		byEvent[tagged.EventID] = append(byEvent[tagged.EventID], tagged)
	}

	total := 0
	for _, ev := range events {
		set := byEvent[ev.ID]
		if err := s.Store.ReplaceOccurrences(ctx, tx, ev.ID, set); err != nil {
			return 0, 0, err
		}
		total += len(set)
	}
	return total, len(skipped), nil
}

// applyRules merges source-label tags with rule tags, applies a rule redaction,
// and reports whether a rule excluded the occurrence.
func (s *Syncer) applyRules(calendarName string, sourceTags []string, o model.Occurrence) (model.Occurrence, bool) {
	var res rules.Result
	if s.Rules != nil {
		res = s.Rules.Evaluate(rules.Subject{
			CalendarName: calendarName,
			Summary:      o.Summary,
			Location:     o.Location,
		})
	}
	if res.Exclude {
		return model.Occurrence{}, false
	}
	if res.Redact {
		o.Summary = normalize.RedactedSummary
		o.Location = ""
	}

	tags := append([]string(nil), sourceTags...)
	for _, t := range res.Tags {
		tags = appendUnique(tags, t)
	}
	o.Tags = tags
	return o, true
}

func appendUnique(ss []string, s string) []string {
	for _, existing := range ss {
		if existing == s {
			return ss
		}
	}
	return append(ss, s)
}

func (s *Syncer) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}
