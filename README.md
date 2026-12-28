# Concordia

Read-only household calendar aggregator. Pulls from Google, Microsoft Graph,
and iCloud (CalDAV) into one local store; serves filterable CalDAV
collections, ICS feeds, and a live web view. LAN only.

See `docs/PROJECT_OUTLINE.md` for the design and `CLAUDE.md` for
contributor and agent guidance.

## Quick start

```
make build
cp deploy/config.example.toml config.toml
$EDITOR config.toml
make migrate
bin/concordiad auth google --account alex@example.com   # or: auth ms-graph / auth icloud --account ...
bin/concordiad                                    # the daemon: serves + syncs on a timer
```

`concordiad` with no arguments runs the daemon: it serves the web view, CalDAV,
and ICS feeds, and the built-in scheduler polls each authorized calendar on its
own jittered interval (`[sync]` in config; `enabled = false` to sync only with
`concordiad sync-once`). Between deltas, each calendar does a full sync of the
rolling window at startup and every `full_resync` (default 24h). That moves the
window forward for unchanged recurring events and applies changed rules to
everything already stored. A calendar that keeps failing is logged
degraded and its error shows on the web view. `concordiad occurrences [--view …]` prints the
current agenda from the terminal. `concordiad backup` writes a verified database
snapshot; see [docs/RUNBOOK.md](docs/RUNBOOK.md) for the daily timer and
restore steps. `GET /metrics` serves sync health in Prometheus text format,
readable with `curl` (the series are listed in the runbook).

## Choosing calendars

Each account is identified by its email and lists exactly the calendars to
pull, by display name or calendar id:

```toml
[[account]]
person    = "alex"
provider  = "ms-graph"
email     = "alex@example.com"
calendars = ["Family", "Holiday"]
```

Every other calendar of the account is ignored, including ones created later,
and nothing from it is stored. An account with no email, or no calendars
listed, pulls nothing. Removing a calendar from the list deletes what was
stored from it; adding it back syncs it in full. `concordiad auth` prints each
calendar with its id and whether it is included.

Entries match the calendar's current name, so a calendar renamed at the
provider must be renamed in `calendars` too, or it is dropped (the log says
so). Listing the calendar id instead survives renames. Renaming an account's
`person` takes effect at the next start: its calendars fully resync so every
stored event carries the new name.

## Web view

The page at the `listen` address opens on the current week, Sunday to
Saturday: all-day and multi-day events run across the top, timed events sit
in their day's column. `prev`, `next`, and `this week` move a week at a time,
within the sync window. `list` shows the next 14 days as an agenda (`days=`
changes the length) and `columns` lays each day out per person.

Filter buttons select any number of people and calendars. An event shows when
it matches one of the selected people and one of the selected calendars; a
group with nothing selected does not filter. Calendar buttons show the
calendar name and its account's email, and each event shows its person and
calendar. The filters live in the URL (`?owner=alex&owner=sam&calendar=...`),
so a filtered week can be bookmarked; calendar keys stay valid across a
calendar rename. The page updates itself when a sync changes something.

The `theme` button in the header cycles auto, light, and dark. Auto follows
the device's light or dark setting. The choice is kept in that browser only,
so each device can pick its own.

## Filtering

Three layers, applied when occurrences are materialized:

- **Owner**: every account belongs to a person; every occurrence inherits it.
- **Source labels**: a Google event's color and an Outlook event's categories
  become tags automatically, no config.
- **Rules**: an ordered `[[rule]]` list in config, each matching one of
  `match_calendar` / `match_title` / `match_location` (regexps) with an action:

  ```toml
  [[rule]]
  match_title = "(?i)soccer|practice"
  action      = "tag"
  tag         = "kids"

  [[rule]]
  match_calendar = "Holiday"
  action         = "redact"     # occurrence shows as "Busy"; the stored event keeps its detail
  ```

  Rules change what is served, never what is stored. To keep a calendar off
  disk, leave it out of the account's `calendars`.

Set `[serve] summary_prefix = true` if a merged view needs `[owner]` on each
event to tell people apart.

## Access

There is no authentication. Anyone who can reach `[server] listen` can read
everything it serves: the web view, ICS feeds, CalDAV, and `/metrics` (which
lists calendar and account names, including account emails). Only the
calendars each account lists are stored, and those are readable in full. Keep
the listener on a trusted LAN, and never forward it from the internet. Adding auth is planned.
