package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bhaskell/Concordia/internal/model"
	"github.com/bhaskell/Concordia/internal/syncer"
)

func scrape(t *testing.T, m *daemonMetrics) string {
	t.Helper()
	var b strings.Builder
	if err := m.reg.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// sample returns the value of the series whose line starts with prefix.
func sample(t *testing.T, out, prefix string) (float64, bool) {
	t.Helper()
	for line := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(line, prefix+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			if err != nil {
				t.Fatalf("parsing %q: %v", line, err)
			}
			return v, true
		}
	}
	return 0, false
}

func TestDaemonMetricsRecordSync(t *testing.T) {
	m := newDaemonMetrics(filepath.Join(t.TempDir(), "missing.db"), t.TempDir(), time.Now())
	cal := model.Calendar{DisplayName: "Family"}
	acct := model.Account{DisplayName: "Work", Provider: model.ProviderGraph}

	m.RecordSync(syncer.SyncReport{Calendar: cal, Account: acct, Full: true, Failures: 1})
	m.RecordSync(syncer.SyncReport{Calendar: cal, Account: acct, Full: true, Failures: 2, Degraded: true})
	m.RecordSync(syncer.SyncReport{
		Calendar: cal, Account: acct, Full: true, OK: true, Duration: 1500 * time.Millisecond,
		Result: syncer.Result{Changed: 7, Deleted: 2, Occurrences: 40, Skipped: 1},
	})
	m.RecordSync(syncer.SyncReport{
		Calendar: cal, Account: acct, OK: true, Result: syncer.Result{Changed: 1, Occurrences: 3, Skipped: 2},
	})
	m.RecordHold(acct, 90*time.Second)

	out := scrape(t, m)
	l := `calendar="Family",account="Work",provider="ms-graph"`
	tests := []struct {
		series string
		want   float64
	}{
		{`concordia_syncs_total{` + l + `,kind="full",result="error"}`, 2},
		{`concordia_syncs_total{` + l + `,kind="full",result="ok"}`, 1},
		{`concordia_syncs_total{` + l + `,kind="delta",result="ok"}`, 1},
		{`concordia_consecutive_failures{` + l + `}`, 0},
		{`concordia_calendar_degraded{` + l + `}`, 0},
		{`concordia_events_changed_total{` + l + `}`, 8},
		{`concordia_events_deleted_total{` + l + `}`, 2},
		{`concordia_occurrences_rebuilt_total{` + l + `}`, 43},
		{`concordia_events_skipped_total{` + l + `}`, 3},
		{`concordia_throttle_holds_total{account="Work",provider="ms-graph"}`, 1},
		{`concordia_throttle_hold_seconds_total{account="Work",provider="ms-graph"}`, 90},
	}
	for _, tt := range tests {
		got, ok := sample(t, out, tt.series)
		if !ok {
			t.Errorf("missing %s in:\n%s", tt.series, out)
		} else if got != tt.want {
			t.Errorf("%s = %v, want %v", tt.series, got, tt.want)
		}
	}
	if ts, _ := sample(t, out, `concordia_last_success_timestamp_seconds{`+l+`}`); time.Since(time.Unix(int64(ts), 0)) > time.Minute {
		t.Errorf("last success timestamp = %v, want about now", ts)
	}
	// A missing database and an empty backup dir are unknown, not zero.
	for _, name := range []string{"concordia_db_size_bytes", "concordia_last_backup_age_seconds"} {
		if strings.Contains(out, name+" ") {
			t.Errorf("%s reported without a value to report:\n%s", name, out)
		}
	}
}

func TestDaemonMetricsDegradedWhileFailing(t *testing.T) {
	m := newDaemonMetrics("", t.TempDir(), time.Now())
	cal := model.Calendar{DisplayName: "Primary"}
	acct := model.Account{DisplayName: "Gmail", Provider: model.ProviderGoogle}
	m.RecordSync(syncer.SyncReport{Calendar: cal, Account: acct, Failures: 5, Degraded: true})

	out := scrape(t, m)
	l := `{calendar="Primary",account="Gmail",provider="google"}`
	if v, _ := sample(t, out, "concordia_calendar_degraded"+l); v != 1 {
		t.Errorf("degraded = %v, want 1", v)
	}
	if v, _ := sample(t, out, "concordia_consecutive_failures"+l); v != 5 {
		t.Errorf("failures = %v, want 5", v)
	}
	if _, ok := sample(t, out, "concordia_last_success_timestamp_seconds"+l); ok {
		t.Error("last success reported for a calendar that never succeeded")
	}
}

func TestDaemonMetricsFileGauges(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "concordia.db")
	if err := os.WriteFile(db, make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db+"-wal", make([]byte, 24), 0o600); err != nil {
		t.Fatal(err)
	}
	backups := filepath.Join(dir, "backups")
	if err := os.Mkdir(backups, 0o700); err != nil {
		t.Fatal(err)
	}
	newest := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	for _, name := range []string{
		backupName(newest.Add(-24 * time.Hour)),
		backupName(newest),
		"concordia-99999999-999999.db.tmp", // not a finished snapshot
		"notes.txt",
	} {
		if err := os.WriteFile(filepath.Join(backups, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	out := scrape(t, newDaemonMetrics(db, backups, time.Now().Add(-time.Minute)))
	if v, _ := sample(t, out, "concordia_db_size_bytes"); v != 1024 {
		t.Errorf("db size = %v, want 1024 (db plus WAL)", v)
	}
	age, ok := sample(t, out, "concordia_last_backup_age_seconds")
	if !ok || age < 2*3600 || age > 2*3600+60 {
		t.Errorf("backup age = %v (present %v), want about 7200", age, ok)
	}
	if v, _ := sample(t, out, "concordia_uptime_seconds"); v < 60 {
		t.Errorf("uptime = %v, want at least 60", v)
	}
}
