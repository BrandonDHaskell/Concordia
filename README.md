# Concordia

Read-only household calendar aggregator. Pulls from Google and Microsoft Graph
(iCloud CalDAV is planned) into one local store; serves filterable CalDAV
collections, ICS feeds, and a live web view. LAN only.

See `docs/PROJECT_OUTLINE.md` for the design and `CLAUDE.md` for
contributor and agent guidance.

## Quick start

```
make build
cp deploy/config.example.toml config.toml
$EDITOR config.toml
make migrate
bin/concordiad auth google --account Gmail        # or: auth graph --account "..."
bin/concordiad                                    # the daemon: serves + syncs on a timer
```

`concordiad` with no arguments runs the daemon: it serves the web view, CalDAV,
and ICS feeds, and the built-in scheduler polls each authorized calendar on its
own jittered interval (`[sync]` in config; `enabled = false` to sync only with
`concordiad sync-once`). Between deltas, each calendar does a full sync of the
rolling window at startup and every `full_resync` (default 24h). That moves the
window forward for unchanged recurring events and applies changed rules or
redaction to everything already stored. A calendar that keeps failing is logged
degraded and its error shows on the web view. `concordiad occurrences [--view …]` prints the
current agenda from the terminal. `concordiad backup` writes a verified database
snapshot; see [docs/RUNBOOK.md](docs/RUNBOOK.md) for the daily timer and
restore steps. `GET /metrics` serves sync health in Prometheus text format,
readable with `curl` (the series are listed in the runbook).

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
  match_calendar = "Work"
  action         = "redact"     # occurrence shows as "Busy"; the stored event keeps its detail
  ```

- **Calendar redaction**: to keep a calendar's detail off disk entirely, list
  it on its account instead of using a rule:

  ```toml
  [[account]]
  # ...
  redact_calendars = ["Calendar"]   # display name or remote id
  ```

  Its events are reduced to "Busy" blocks at ingest. It takes effect at the next
  daemon start: turning it on scrubs detail already stored, and turning it off
  brings the detail back at the next sync. Backups taken before it was turned
  on still contain the detail.

**Views** are named predicates over owner and tags with a stable meaning:

```toml
[[view]]
name      = "no-work"
predicate = "not tag:work"

[[view]]
name      = "alex-kids"
predicate = "owner:alex and tag:kids"
```

Inspect the result: `concordiad occurrences [--owner X] [--tag Y] [--view Z] [--days N]`.

## Web view

In the URLs below, `<server>` is the host Concordia runs on and 8080 is the port
in `[server] listen`.

Open `http://<server>:8080/` for the planning screen: upcoming events grouped by
day, one colour per person, with filter chips for each person, each configured
view, and the tags in view. Chips toggle a query param and update the page in
place (htmx, no page reload). Set `[serve] timezone` to the zone
events should be shown in.

The page updates itself over SSE within a couple of seconds of a sync, keeping
the active filters. Overlapping events are flagged, with a per-day count. The
`columns` toggle switches to a per-person column grid for each day.

## Connecting a client

The daemon serves read-only CalDAV and ICS on `[server] listen`.

**CalDAV** (DAVx5, KOrganizer, iOS/macOS Calendar): point the client at

```
http://<server>:8080/dav/principal/
```

It discovers one collection per person (`.../cal/p-<name>/`) and one per view
(`.../cal/v-<view>/`). Writes are refused. Each event's ETag is a hash of its
content, so a client refresh lists the ETags in one request and downloads only
the events that changed; a few minutes is a fine refresh interval. The
`sync-collection` REPORT is not supported (see M5 in the outline).

**ICS subscription** (anything that takes a URL):

```
http://<server>:8080/feeds/all.ics          every person, merged
http://<server>:8080/feeds/p-<name>.ics      one person
http://<server>:8080/feeds/v-<view>.ics      one view
```

Set `[serve] summary_prefix = true` if a merged view needs `[owner]` on each
event to tell people apart.

## Access

There is no authentication. Anyone who can reach `[server] listen` can read
everything it serves: the web view, ICS feeds, CalDAV, and `/metrics` (which
lists calendar and account names). A calendar listed in `redact_calendars`
never stores its events' detail, so only busy blocks are exposed for it; everything else is
readable in full. Keep the listener on a trusted LAN, and never forward it from the internet. Adding auth is planned.
