package main

import (
	"os"
	"slices"
	"strings"
	"time"

	"github.com/bhaskell/Concordia/internal/metrics"
	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/syncer"
)

// daemonMetrics turns scheduler reports into metrics. Labels carry calendar and
// account display names and the provider, never tokens, URLs or error text.
type daemonMetrics struct {
	reg *metrics.Registry

	syncs       *metrics.Counter
	duration    *metrics.Gauge
	lastSuccess *metrics.Gauge
	failures    *metrics.Gauge
	degraded    *metrics.Gauge
	changed     *metrics.Counter
	deleted     *metrics.Counter
	occurrences *metrics.Counter
	skipped     *metrics.Counter
	holds       *metrics.Counter
	holdSeconds *metrics.Counter
}

var calLabels = []string{"calendar", "account", "provider"}

// newDaemonMetrics registers every series. dbPath and backups are read at
// scrape time, so the values are current without a background poller.
func newDaemonMetrics(dbPath, backups string, started time.Time) *daemonMetrics {
	r := metrics.NewRegistry()
	m := &daemonMetrics{
		reg: r,
		syncs: r.Counter("concordia_syncs_total",
			"Sync attempts by kind (delta or full) and result (ok or error).",
			append(slices.Clone(calLabels), "kind", "result")...),
		duration: r.Gauge("concordia_sync_duration_seconds",
			"Duration of the most recent sync attempt.", calLabels...),
		lastSuccess: r.Gauge("concordia_last_success_timestamp_seconds",
			"Unix time of the most recent successful sync.", calLabels...),
		failures: r.Gauge("concordia_consecutive_failures",
			"Sync failures since the last success.", calLabels...),
		degraded: r.Gauge("concordia_calendar_degraded",
			"1 when the calendar has failed degraded_after times in a row.", calLabels...),
		changed: r.Counter("concordia_events_changed_total",
			"Events written by successful syncs.", calLabels...),
		deleted: r.Counter("concordia_events_deleted_total",
			"Events tombstoned by successful syncs.", calLabels...),
		occurrences: r.Counter("concordia_occurrences_rebuilt_total",
			"Occurrences rebuilt by successful syncs.", calLabels...),
		skipped: r.Counter("concordia_events_skipped_total",
			"Events that failed to normalize and series that failed to expand, left out of successful syncs.", calLabels...),
		holds: r.Counter("concordia_throttle_holds_total",
			"Times a provider throttled an account.", "account", "provider"),
		holdSeconds: r.Counter("concordia_throttle_hold_seconds_total",
			"Total Retry-After time providers asked an account to wait.", "account", "provider"),
	}

	r.GaugeFunc("concordia_uptime_seconds", "Seconds since the daemon started.",
		func() (float64, bool) { return time.Since(started).Seconds(), true })
	r.GaugeFunc("concordia_db_size_bytes", "Size of the SQLite database plus its WAL.",
		func() (float64, bool) { return dbSize(dbPath) })
	r.GaugeFunc("concordia_last_backup_age_seconds",
		"Seconds since the newest snapshot in the default backup directory.",
		func() (float64, bool) {
			t, ok := newestBackup(backups)
			if !ok {
				return 0, false
			}
			return time.Since(t).Seconds(), true
		})
	return m
}

func (m *daemonMetrics) RecordSync(rep syncer.SyncReport) {
	l := []string{rep.Calendar.DisplayName, rep.Account.DisplayName, rep.Account.Provider}
	kind, result := "delta", "ok"
	if rep.Full {
		kind = "full"
	}
	if !rep.OK {
		result = "error"
	}
	m.syncs.Inc(append(slices.Clone(l), kind, result)...)
	m.duration.Set(rep.Duration.Seconds(), l...)
	m.failures.Set(float64(rep.Failures), l...)
	m.degraded.Set(boolValue(rep.Degraded), l...)
	if rep.OK {
		m.lastSuccess.Set(float64(time.Now().Unix()), l...)
		m.changed.Add(float64(rep.Result.Changed), l...)
		m.deleted.Add(float64(rep.Result.Deleted), l...)
		m.occurrences.Add(float64(rep.Result.Occurrences), l...)
		m.skipped.Add(float64(rep.Result.Skipped), l...)
	}
}

func (m *daemonMetrics) RecordHold(acct model.Account, d time.Duration) {
	m.holds.Inc(acct.DisplayName, acct.Provider)
	m.holdSeconds.Add(d.Seconds(), acct.DisplayName, acct.Provider)
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// dbSize counts the WAL too: between checkpoints it can hold a large share of
// the data, and a WAL that never shrinks is worth seeing.
func dbSize(path string) (float64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	size := fi.Size()
	if wal, err := os.Stat(path + "-wal"); err == nil {
		size += wal.Size()
	}
	return float64(size), true
}

// newestBackup reads the time from the snapshot names, which are UTC and
// written by "concordiad backup", rather than from mtimes that a copy or
// restore can change.
func newestBackup(dir string) (time.Time, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, false
	}
	var newest time.Time
	for _, e := range entries {
		if !e.Type().IsRegular() || !backupPattern.MatchString(e.Name()) {
			continue
		}
		stamp := strings.TrimSuffix(strings.TrimPrefix(e.Name(), "concordia-"), ".db")
		t, err := time.Parse("20060102-150405", stamp)
		if err != nil {
			continue
		}
		if t.After(newest) {
			newest = t
		}
	}
	return newest, !newest.IsZero()
}
