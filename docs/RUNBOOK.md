# Concordia runbook

## Backup and restore

### What is backed up

The SQLite database only: accounts, calendars, sync tokens, events, and
occurrences. For calendars marked `redact`, the summary, location,
description, and attendees were dropped at ingest, so that detail is not in
the database or its backups.

These are deliberately **not** in a backup and must be kept or recreated
separately:

- OAuth refresh tokens, `/var/lib/concordia/tokens/*.json`. After a loss,
  re-run `concordiad auth google|graph --account …` for each account.
- The encrypted Google client secret, `/etc/concordia/google_oauth.cred`
  (re-create it from the client secret JSON with `systemd-creds encrypt`).
- `/etc/concordia/config.toml`. Keep it in version control or with your other
  host config.

### How snapshots are made

`concordiad backup` writes a snapshot with SQLite's `VACUUM INTO` while the
daemon keeps running. Each snapshot is a single self-contained file (no `-wal`
or `-shm`), mode 0600, and passes `PRAGMA integrity_check` and a migration
check before it replaces anything. Files are named
`concordia-YYYYMMDD-HHMMSS.db` in UTC. Only files matching that name are
pruned, so anything else you put in the directory is left alone.

### Install the daily timer

```
sudo install -m 0644 deploy/concordia-backup.service deploy/concordia-backup.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now concordia-backup.timer
```

The timer runs at about 03:00 (with up to 15 minutes of random delay), and
catches up at the next boot if `tranquility` was off. Snapshots go to
`/var/lib/concordia/backups`, keeping the newest seven. Change `-keep` in the
service to keep more.

### Check that backups are running

```
systemctl list-timers concordia-backup.timer
journalctl -u concordia-backup.service -n 20
ls -l /var/lib/concordia/backups
```

A successful run logs `backup written` with the path, size, and duration. A
failed run exits non-zero, so it shows as failed in `systemctl status`.

### Take a backup now

```
sudo systemctl start concordia-backup.service
```

Or, to write somewhere else (for example before an upgrade):

```
sudo -u concordia concordiad backup -config /etc/concordia/config.toml -out /var/lib/concordia/pre-upgrade -keep 3
```

### Restore

1. Stop the daemon:

   ```
   sudo systemctl stop concordiad
   ```

2. Move the current database and its WAL files aside rather than deleting
   them:

   ```
   cd /var/lib/concordia
   sudo -u concordia mkdir -p replaced
   sudo -u concordia mv concordia.db concordia.db-wal concordia.db-shm replaced/ 2>/dev/null
   ```

3. Copy the snapshot into place with the right owner and mode:

   ```
   sudo install -o concordia -g concordia -m 0600 backups/concordia-YYYYMMDD-HHMMSS.db concordia.db
   ```

4. Start the daemon:

   ```
   sudo systemctl start concordiad
   ```

On start the daemon applies any migrations newer than the snapshot, switches
the file back to WAL mode, and runs a full sync of every calendar. Events
changed since the snapshot was taken come back from the providers then. The
snapshot's sync tokens may have expired; providers report that, and Concordia
does a full resync on its own.

If the token files were lost too, the calendars show as degraded on the web
view until each account is re-authorized with `concordiad auth`.

### Off-host copies

Not automated yet. Snapshots stay on `tranquility` until a transfer to the Pi is
set up. Until then, copy one off by hand when it matters, for example before an
upgrade or a disk change.

## Metrics

The daemon serves `GET /metrics` on its web listener, in Prometheus text
format. Read it with `curl` (use the `listen` address from
`/etc/concordia/config.toml`):

```
curl -s http://127.0.0.1:8080/metrics | grep -v '^#'
```

A Prometheus server or agent can scrape the same URL unchanged.

### Per calendar

Labelled `calendar`, `account` (display names) and `provider`. A calendar
appears after its first sync attempt.

| Series | Type | Meaning |
|---|---|---|
| `concordia_syncs_total` | counter | Sync attempts, also labelled `kind` (`delta` or `full`) and `result` (`ok` or `error`) |
| `concordia_sync_duration_seconds` | gauge | Duration of the most recent attempt |
| `concordia_last_success_timestamp_seconds` | gauge | Unix time of the most recent success |
| `concordia_consecutive_failures` | gauge | Failures since the last success |
| `concordia_calendar_degraded` | gauge | 1 once failures reach `degraded_after` |
| `concordia_events_changed_total` | counter | Events written by successful syncs |
| `concordia_events_deleted_total` | counter | Events tombstoned by successful syncs |
| `concordia_occurrences_rebuilt_total` | counter | Occurrences rebuilt by successful syncs |

### Per account

Labelled `account` and `provider`. Throttling is per mailbox, so a hold pauses
every calendar on the account.

| Series | Type | Meaning |
|---|---|---|
| `concordia_throttle_holds_total` | counter | Times a provider throttled the account |
| `concordia_throttle_hold_seconds_total` | counter | Total `Retry-After` time asked for |

### Process

| Series | Type | Meaning |
|---|---|---|
| `concordia_uptime_seconds` | gauge | Seconds since the daemon started |
| `concordia_db_size_bytes` | gauge | Database file plus its WAL |
| `concordia_last_backup_age_seconds` | gauge | Seconds since the newest snapshot in `/var/lib/concordia/backups` |

A file-based series is left out of the output, not reported as zero, when there
is nothing to measure (no database file, no snapshots yet). The backup age
only covers the default directory, so snapshots written with `--out` elsewhere
do not count.

### What to look for

- `concordia_calendar_degraded` at 1: the calendar has failed repeatedly. The
  web view shows its error; `journalctl -u concordiad` has the detail.
- `concordia_last_backup_age_seconds` above about 26 hours (daily timer plus
  its randomized delay): the backup timer is not running. See
  [Check that backups are running](#check-that-backups-are-running).
- `concordia_throttle_hold_seconds_total` growing fast: a provider is
  throttling the account, and syncs for it are paused accordingly.

Labels never carry tokens, URLs or error text. Counters reset when the daemon
restarts.
