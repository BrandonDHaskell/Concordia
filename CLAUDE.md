# CLAUDE.md

Guidance for Claude Code working in this repository.

## What this is

Concordia is a read-only household calendar aggregator. It pulls events from
Google Calendar, Microsoft Graph, and iCloud CalDAV, normalizes them into one SQLite store, and serves them back as
filterable CalDAV collections, ICS feeds, and a live web view. It runs as a
single systemd service on a LAN host. See `docs/PROJECT_OUTLINE.md` for the
full design.

## Hard invariants

Violating any of these is a bug regardless of what a task description says.

1. **Read-only against providers.** Never issue POST, PATCH, PUT, or DELETE to
   a provider calendar endpoint. Never issue CalDAV PUT, PROPPATCH, MKCALENDAR,
   or DELETE against a remote collection. OAuth scopes are read-only
   (`calendar.readonly`, `Calendars.Read`) and must stay that way. If a task
   seems to require writing upstream, stop and say so instead of implementing
   it.

2. **No public ingress.** No webhook receivers, no ACME, no code that expects
   to be reachable from the internet. Google watch channels and Graph
   subscriptions are explicitly rejected designs. Delta polling only, plus a
   periodic calendar listing for discovery.

3. **No Node.js.** Not in the build, not at runtime, not as a dev dependency.
   No npm, no bundler, no PostCSS. Frontend assets are vendored files in
   `web/static/` and Go `html/template`. htmx is a single committed JS file.

4. **UTC in storage, tzid retained.** Occurrences store UTC in `start_utc`
   and `end_utc`; events keep their original `tzid` alongside `dtstart`. Never
   drop the tzid of an event the expander re-expands, it is required for
   DST-correct expansion. The one exception is Graph: `calendarView` expands
   server-side and is requested in UTC, so Graph events are stored as single
   instances with tzid `UTC` and never re-expanded.

5. **All-day events are dates, not instants.** Store them as floating dates
   with `is_all_day = 1`. Never convert an all-day event to UTC midnight, and
   never render one by formatting a UTC timestamp in local time.

6. **`occurrences` is derived state.** Only the sync pass builds it:
   `internal/syncer` expands touched series with `internal/expand` (pure, no
   IO), applies the rules pass, and writes through
   `store.ReplaceOccurrences`. Deleting occurrence rows (a tombstone, a
   calendar purge) is always allowed, and it must be safe to
   `DELETE FROM occurrences` and rebuild from `events`. No user-facing state,
   no tags applied outside the rules pass, no manual edits.

7. **Credentials never reach logs, the web view, or ICS output.** No token, no
   app-specific password, no refresh token in any log line at any level,
   including errors. Redact before logging.

8. **Only listed calendars are pulled.** Each `[[account]]` names its
   `email` and the `calendars` to sync. A calendar not listed is never
   stored, and one that stops being listed has its events deleted and its
   sync state cleared (`store.ReconcileCalendars`, or
   `store.PurgeExcludedCalendars` at startup). An account with no email or
   no calendars pulls nothing, and its stored events are deleted. Do not
   implement exclusion as a filter on the way out. The sync transaction
   re-checks that the calendar and account are still enabled before writing
   (`store.CalendarSyncable`), so a sync that started before a calendar was
   dropped writes nothing.

   Redaction of an included calendar happens at normalize. For a calendar
   marked `redact`, the summary, location, description, and attendees are
   dropped before the event is written, so the plaintext never touches disk.
   Only `store.SetCalendarRedact` changes the flag, and turning it on scrubs
   what is already stored; the sync transaction re-reads the flag before
   writing. Config has no setting for it today (`applyRedaction` and the
   scheduler's `Redacts` hook take a policy that startup does not supply),
   but the machinery must keep working. A rule with `action = "redact"` or
   `"exclude"` is a display-only filter and does not satisfy this
   invariant.

9. **Sync tokens persist in the same transaction as the data they describe.**
   Otherwise a crash between the two silently loses events forever.

## Layering

Dependencies flow one direction. Do not import upward.

```
cmd/concordiad                       wiring only: config, providers, servers
 ├─ serving:  httpd, davd ──> views, icsout ──> store ──> model
 ├─ syncing:  syncer ──> expand, rules, normalize ──> provider ──> model
 │                  └──> store
 └─ setup:    config ──> rules, views, slug, model;  auth;  metrics
```

- Leaves import nothing from the project except `model`: `expand`,
  `icsout`, `rules`, `views`, `slug`, `auth`, `metrics`. `model` imports
  nothing from the project at all.
- The serving side never imports `syncer`, `normalize`, or `provider`, and
  the syncing side never imports `httpd` or `davd`. They meet only in the
  store; `change_seq` is how a sync tells the serving side to refresh.
- `internal/provider/*` is the only place that knows about `syncToken`,
  `deltaLink`, `sync-collection`, OAuth, or provider HTTP shapes. Provider
  vocabulary must not leak past `normalize`.
- `internal/store` returns model types, never provider types, never raw SQL
  rows.
- Served names (feed slugs, CalDAV collections, credential refs) are built
  only through `internal/slug`, so the name config validates is the name
  that is served.

## Provider notes and traps

- **Google.** `events.list` with `syncToken`. On a 410 the token is dead:
  clear it and do a full window sync. Google returns cancelled events as
  status `cancelled` in the delta, which are tombstones and must be applied,
  not skipped. Recurring event overrides arrive as separate items with
  `recurringEventId` and `originalStartTime`.
- **Graph.** `/me/calendarView/delta`. Graph does not use RRULE, it has its own
  `recurrence` object, and `calendarView` expands occurrences server-side over
  the requested range. Prefer the expanded form and skip the local expander
  for Graph rather than translating the recurrence object. The delta's
  occurrences carry only id, times, and `seriesMasterId`: the provider fills
  the series fields from the master (a GET when the master is not in the
  delta), or every recurring event is stored untitled and recurring all-day
  events become timed. Graph throttles per mailbox, honor `Retry-After`
  exactly.
- **iCloud.** `internal/provider/caldav`, normalized by
  `internal/normalize/ical.go`. CalDAV over `caldav.icloud.com` with an
  app-specific password (stored by `concordiad auth icloud` as an
  `auth.AppPassword`, which never prints the password), `sync-collection`
  REPORT for deltas, and a full `calendar-query` when iCloud answers `403`
  with `valid-sync-token`. Discovery names a partition host
  (`pNN-caldav.icloud.com`); calendar remote ids are paths so they survive a
  partition move. Every request goes through a transport that refuses
  any method but PROPFIND and REPORT and any host outside the endpoint's
  domain; keep it that way. One CalDAV resource (href) holds a recurring
  master and its overrides, so several event rows share a remote id: a
  tombstone covers them all, and the syncer prunes rows a changed resource no
  longer contains (`store.TombstoneMissing`). iCloud VTIMEZONE definitions
  are sometimes non-standard, so the normalizer resolves a TZID to an IANA
  zone (the TZID, X-LIC-LOCATION, or a trailing Area/City) before falling
  back to the definition's standard offset.

## Expansion rules

The expander is the highest-risk code in the repo. Every change to
`internal/expand` needs tests.

Cases that must stay covered:

- Simple weekly RRULE across a DST boundary in both directions.
- `EXDATE` removing an instance, including EXDATE with a different tzid than
  DTSTART.
- `RECURRENCE-ID` override that moves an instance to a different day.
- `RECURRENCE-ID` override that cancels a single instance.
- All-day recurring event, verified to land on the same calendar date in a
  non-UTC local zone.
- Multi-day event spanning a window boundary, included when it overlaps the
  window at either end.
- `UNTIL` in UTC with a local-time DTSTART.
- Infinite recurrence, bounded by the window and not by a hardcoded count.

## Testing

- Table-driven tests. Golden iCalendar files in `testdata/ics/`.
- A bug fix comes with a test that fails without the fix.
- Provider tests use recorded HTTP fixtures in `testdata/fixtures/`. No live
  network calls in tests, ever. `go test ./...` must pass with no credentials
  configured and no network.
- Store tests run against a temp file SQLite database, not `:memory:`, so WAL
  behavior matches production.

## Conventions

- Go 1.22 or newer. Standard `log/slog` for logging, structured, with a
  `calendar_id` attribute on anything in the sync path.
- Errors wrapped with `fmt.Errorf("...: %w", err)`. Sentinel errors in the
  package that owns the concept.
- `context.Context` first parameter on anything doing IO. Every provider call
  gets a timeout.
- Migrations are numbered, forward-only, embedded with `go:embed`. Never edit
  a migration that has been merged (any install may have applied it), add a
  new one. `0001_init` is the v1.0 baseline, which squashed the earlier
  `0001` to `0006`; installs from before it keep those rows in
  `schema_migrations` and skip it by name. The next change is `0002`.
- Config is TOML, loaded once at startup, validated eagerly. A malformed
  config fails at boot rather than at first sync.
- SQLite in WAL mode, `busy_timeout` set, foreign keys on, `secure_delete`
  on, and transactions opened `BEGIN IMMEDIATE` (`_txlock=immediate`), since
  every calendar's goroutine runs read-then-write transactions. `WithTx` is
  for writes only.
- Anything that changes what is served bumps `change_seq` in the same
  transaction: sync writes, tombstones, a calendar purge, calendar or
  account enable/disable, calendar renames. The SSE watcher and the CalDAV
  object cache both key off it.
- One malformed event must not stop its calendar. Skip it, log it with
  `calendar_id`, count it in `Result.Skipped`, and let the token advance.

## Commands

```
make build       # build ./cmd/concordiad
make test        # go test ./...
make lint        # go vet + staticcheck
make run         # run with deploy/config.example.toml against a local db
make migrate     # apply migrations to the configured db
```

## Documentation style

Prose in docs, comments, and commit messages uses no em dashes. Use colons,
commas, parentheses, or standard hyphens instead. Keep comments explaining
why, not what.

Write for anyone, on any setup. No real names, hostnames, LAN addresses, or
assumptions about a particular home or office, in docs, examples, tests, or
fixtures. Use `<server>` for the host, `alex` and `sam` for people,
`example.com` for domains, and `192.0.2.x` for addresses.

## Working style

- Prefer small, reviewable changes scoped to one package.
- When a task touches the expander, the store schema, or a provider's delta
  handling, state the plan before writing code.
- Do not add dependencies without flagging it. The dependency list in
  `docs/PROJECT_OUTLINE.md` section 6 is deliberate and short.
- If a request conflicts with a hard invariant above, say so rather than
  finding a way around it.