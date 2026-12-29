# Concordia runbook

## Install and upgrade

Concordia runs on one Linux host with systemd, as the `concordiad` service,
under a system user `concordia`. In the commands here, `<server>` stands for
that host's name or address. Its state (database, OAuth tokens, backups) lives in
`/var/lib/concordia`, and its config and encrypted client secret in
`/etc/concordia`.

### Build

Build on a workstation. The binary is pure Go (no cgo), so it cross-compiles
for any target. Match `GOARCH` to the host: `ssh <server> uname -m` prints
`x86_64` for `amd64` or `aarch64` for `arm64`.

```
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o bin/concordiad ./cmd/concordiad
scp bin/concordiad deploy/concordiad.service deploy/concordia-backup.service \
    deploy/concordia-backup.timer deploy/config.example.toml <server>:
```

The commands below run on the server, from the directory the files were
copied to.

### First install

1. Create the service user:

   ```
   sudo useradd --system --no-create-home --home-dir /var/lib/concordia \
       --shell /usr/sbin/nologin concordia
   ```

2. Install the binary:

   ```
   sudo install -m 0755 concordiad /usr/local/bin/concordiad
   ```

3. Install and edit the config:

   ```
   sudo install -d -m 0755 /etc/concordia
   sudo install -m 0640 -g concordia config.example.toml /etc/concordia/config.toml
   sudoedit /etc/concordia/config.toml
   ```

   - `listen`: `127.0.0.1` is reachable only from the host itself. For phones
     and other devices, use `0.0.0.0:8080` or the host's LAN address. There
     is no authentication (see the README's Access section), so never forward
     this port from the internet.
   - `database`: `/var/lib/concordia/concordia.db`.
   - Delete the `[google] credential_file` line: in production the client
     secret comes from the systemd credential.
   - Set the real accounts, rules, views and `timezone`.

   The config holds no secrets (the Graph client id is public), so it is
   readable by the `concordia` group.

4. Encrypt the Google OAuth client secret (skip if there are no Google
   accounts):

   ```
   sudo systemd-creds encrypt --name=google_oauth client_secret_XXXX.json /etc/concordia/google_oauth.cred
   shred -u client_secret_XXXX.json
   ```

   The credential is bound to this host's key, so it cannot be decrypted
   elsewhere. `--name` must be `google_oauth` to match the unit.

   On a host without disk encryption or a TPM, `systemd-creds` warns that
   `/var/lib/systemd/credential.secret` is not on encrypted media. The
   credential still works and stays unreadable to other users, but anyone
   with root or the raw disk can decrypt it. Full-disk encryption or a TPM
   closes that gap.

   With no Google accounts, there is no `.cred` file, and systemd refuses to
   start a unit whose credential file is missing. Remove the
   `LoadCredentialEncrypted=` line from the unit in that case.

5. Install and start the service:

   ```
   sudo install -m 0644 concordiad.service /etc/systemd/system/
   sudo systemctl daemon-reload
   sudo systemctl enable --now concordiad
   ```

   systemd creates `/var/lib/concordia` owned by `concordia`, and the daemon
   creates the database and applies migrations on its first start. With no
   accounts authorized yet it serves an empty agenda.

6. Authorize each account. `concordiad auth` needs the same state directory
   and client secret as the service, so run it as a transient unit with the
   same settings (drop the `LoadCredentialEncrypted` property for Graph):

   ```
   sudo systemd-run --pty --wait --collect \
       -p User=concordia -p Group=concordia -p StateDirectory=concordia \
       -p LoadCredentialEncrypted=google_oauth:/etc/concordia/google_oauth.cred \
       /usr/local/bin/concordiad auth google --account alex@example.com -config /etc/concordia/config.toml
   ```

   It prints an authorization URL and waits. The provider redirects the
   browser to `http://127.0.0.1:<port>/callback`, and `127.0.0.1` is the
   machine the browser runs on, so when you sign in from a workstation the
   redirect never reaches the server on its own. Hand it over in one of two
   ways:

   - **Paste the callback address** (simplest). Open the URL, approve
     access, and let the browser fail with "refused to connect". Copy the
     full address from the address bar, then in a second terminal run:

     ```
     ssh <server> 'read -r u; curl -sS "$u"'
     ```

     Paste the address and press Enter. Reading it from standard input keeps
     your shell from mangling it: Microsoft codes contain `!`, which bash
     history expansion rewrites inside double quotes.

   - **Forward the port.** Read `<port>` from the printed URL, start the
     tunnel in a second terminal, and only then open the URL:

     ```
     ssh -N -L <port>:127.0.0.1:<port> <server>
     ```

     The port is random on every run, so the tunnel has to be started fresh
     for each sign-in.

   `sudo` needs a terminal for its password prompt, so run these from an
   interactive terminal (use `ssh -t <server> 'sudo ...'` when running them
   remotely). The callback code is single-use and expires within minutes; do
   not paste it anywhere else.

   An iCloud account has no browser step: drop the `LoadCredentialEncrypted`
   property, run `auth icloud`, and type the app-specific password at the
   prompt (`--pty` gives it the terminal it needs to hide the password):

   ```
   ssh -t <server> 'sudo systemd-run --pty --wait --collect \
       -p User=concordia -p Group=concordia -p StateDirectory=concordia \
       /usr/local/bin/concordiad auth icloud --account sam@example.com -config /etc/concordia/config.toml'
   ```

   See [docs/PROVIDERS.md](PROVIDERS.md#icloud) for creating the password.

   The OAuth flow times out after five minutes. On success, either command
   lists the account's calendars. The running daemon picks the account up within `rescan`
   (default 5 minutes), or at once after `sudo systemctl restart concordiad`.

   You do not need to re-run `auth` when calendars change later. Every
   `rescan`, the daemon re-lists each account's calendars: a new one starts
   syncing if the account's `calendars` lists it and is otherwise never
   stored, one the provider no longer lists is disabled and drops out of the
   web view, feeds and CalDAV, and a renamed one is re-checked against
   `calendars`. A calendar removed from `calendars`, or an account removed
   from the config or left with no email or calendars, has its stored events
   deleted at the next daemon start. A calendar the provider stopped listing
   keeps its data and comes back if it reappears.

7. Check it:

   ```
   systemctl status concordiad
   journalctl -u concordiad -f
   curl -s http://<listen>/healthz
   curl -s http://<listen>/metrics | grep -v '^#'
   ```

   `<listen>` is the `listen` value from `/etc/concordia/config.toml`, for
   example `192.0.2.10:8080`. A daemon bound to a LAN address does not answer
   on `127.0.0.1`.

   Each calendar logs a `calendar window resynced` line after its first full
   sync, and its series appear in `/metrics`. Then open the web view from
   another machine on the LAN. If it does not load there, check the `listen`
   address and any host firewall: port 8080 needs to be open to the LAN only.

8. Install the backup timer: see
   [Install the daily timer](#install-the-daily-timer).

### Upgrade

Build on a workstation for the server's architecture and copy the binary over
(`GOARCH=arm64` for a Raspberry Pi):

```
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o concordiad ./cmd/concordiad
scp concordiad <server>:
```

Then on the server, from the directory holding the copy:

```
sudo systemctl start concordia-backup.service        # snapshot first; waits until done
sudo cp -p /usr/local/bin/concordiad /usr/local/bin/concordiad.prev
sudo install -m 0755 concordiad /usr/local/bin/concordiad
sudo systemctl restart concordiad
journalctl -u concordiad -n 30
```

If the release changed a unit file, install it and run
`sudo systemctl daemon-reload` before the restart. The daemon applies any new
migrations on startup. Open the web view afterwards; asset URLs carry a content
version, so browsers load the new CSS without a forced reload. Remove the
copied binary from your home directory when done.

### Roll back

```
sudo install -m 0755 /usr/local/bin/concordiad.prev /usr/local/bin/concordiad
sudo systemctl restart concordiad
```

That is enough when the release added no migration (no new file under
`migrations/` between the two versions). If it did, the old binary would run
against a schema it does not know: also restore the snapshot taken before the
upgrade, following [Restore](#restore), before starting the old binary.

v1.0 squashed the earlier migrations into one file. A database created by v1.0
or later cannot be opened by a binary from before v1.0, which tries to apply
migrations the database already has and stops at startup. An install that was
upgraded to v1.0 from an earlier version is not affected.

## Backup and restore

### What is backed up

The SQLite database only: accounts, calendars, sync tokens, events, and
occurrences. Only calendars listed in an account's `calendars` are stored, so
nothing else is in the database or its backups. Snapshots taken before a
calendar was removed from `calendars` still hold its events: delete those
snapshots if that matters.

These are deliberately **not** in a backup and must be kept or recreated
separately:

- OAuth refresh tokens, `/var/lib/concordia/tokens/*.json`. After a loss,
  re-run `concordiad auth google|ms-graph --account <email>` for each account.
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
catches up at the next boot if the server was off. Snapshots go to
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

Not automated. Snapshots stay on the server, so they do not survive losing its
disk. Copy them to another machine with whatever backup tool you use, or by
hand when it matters, for example before an upgrade or a disk change.

## Metrics

The daemon serves `GET /metrics` on its web listener, in Prometheus text
format. Read it with `curl` (use the `listen` address from
`/etc/concordia/config.toml`):

```
curl -s http://<listen>/metrics | grep -v '^#'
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
| `concordia_events_skipped_total` | counter | Events that failed to normalize and series that failed to expand; the rest of the sync still lands |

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
- `concordia_events_skipped_total` above 0: an event could not be parsed or
  expanded and is missing from that calendar while the rest syncs normally.
  `journalctl -u concordiad | grep skipping` names it by remote id or UID.

Labels never carry tokens, URLs or error text. Counters reset when the daemon
restarts.
