# Provider credential setup

Per-provider steps to get Concordia read access to a calendar account. Google
and Microsoft scopes are read-only, and iCloud requests are limited to reads in
code; Concordia never writes upstream.

## Google

### 1. Create an OAuth client

1. In the Google Cloud console, create (or reuse) a project.
2. APIs & Services > Library: enable **Google Calendar API**.
3. APIs & Services > OAuth consent screen: user type **External**. Add the
   scope `.../auth/calendar.readonly`, then publish the app so its status is
   **In production**. Do this before authorizing any account: while an External
   app is in **Testing**, Google expires its refresh tokens after 7 days, and
   every account stops syncing until it is authorized again. An unverified app
   shows a warning during authorization, which you can continue past, and is
   limited to 100 users. If every account belongs to one Google Workspace
   organization, user type **Internal** avoids both.
4. APIs & Services > Credentials > Create credentials > OAuth client ID, type
   **Desktop app**. Download the JSON (`client_secret_*.json`). It contains an
   `installed` object with `client_id` and `client_secret`.

The same client is shared by every Google account Concordia reads.

If accounts were authorized while the app was in Testing, publish it and then
re-run `concordiad auth google` for each one to replace the expiring token.

### 2. Install the client secret

**Production**, on the server itself (the encrypted file is bound to that host
and cannot be decrypted elsewhere):

```
sudo install -d -m 0755 /etc/concordia
sudo systemd-creds encrypt --name=google_oauth client_secret_XXXX.json /etc/concordia/google_oauth.cred
sudo rm client_secret_XXXX.json
```

`--name=google_oauth` is required. Without it the credential takes its name from
the output file (`google_oauth.cred`), decryption fails the name check, and the
service does not start.

The unit file already has
`LoadCredentialEncrypted=google_oauth:/etc/concordia/google_oauth.cred`, so at
runtime the decrypted secret appears at `$CREDENTIALS_DIRECTORY/google_oauth`
and nowhere on disk.

**Dev checkout:** drop the file next to the config and point at it:

```toml
[google]
credential_file = "google_oauth.json"
```

### 3. Authorize each account

```
concordiad auth google --account alex@example.com
```

`--account` takes the `email` of a `[[account]]` block with
`provider = "google"`. The command:

1. prints an authorization URL (add `--open` to launch a browser),
2. runs a loopback listener on `127.0.0.1` to catch the redirect,
3. exchanges the code (with PKCE) and checks that the signed-in account is
   that email (a Google account's primary calendar id is its address),
   refusing to save the token otherwise,
4. writes the token to `<state-dir>/tokens/google-<email slug>.json` with
   0600 perms,
5. prints every calendar of the account with its id, marked included or not
   included, and records the included ones in the database.

Copy the names you want into the account's `calendars` list. Until it lists
at least one, nothing is synced for the account.

Use the names this command prints, not the ones Google Calendar's web page
shows. The page labels the account's main calendar with the owner's name, but
the API names it by the account's email, so list it as `alex@example.com`. An
entry that matches nothing is logged at every start as `calendars entry
matches no calendar of the account`, and that calendar is not synced.

If you run this over SSH without a local browser, forward the loopback port the
command prints, or run it on a workstation that shares the config and state
directory.

The refresh token is rewritten in place whenever it rotates. Keep the `tokens/`
directory out of any backup set.

### 4. Run a sync

```
concordiad sync-once --account alex@example.com          # all of the account's calendars
concordiad sync-once --account alex@example.com --calendar alex@example.com
concordiad sync-once --account alex@example.com --full   # ignore the token, re-fetch the window
```

`sync-once` pulls the delta, normalizes and stores events, and rebuilds
occurrences for the rolling window, all in one transaction per calendar. It
advances the stored sync token, so the next run only sees changes. The daemon
does the same on a schedule.

A delta only carries changed events, so it never moves the window. A full sync
(`--full`, or the daemon's `[sync] full_resync`, default 24h) re-fetches the
whole current window: it re-expands every series to the new window edge, picks
up events that were beyond the edge at the last full sync, and tombstones stored
events the provider no longer returns for the window (including ones that have
fallen behind it).

### Notes and traps

- `events.list` with `syncToken`. A 410 means the token is dead: Concordia
  clears it and does a full window resync automatically.
- Cancelled events arrive in the delta with status `cancelled` and are applied
  as tombstones.
- Recurring-event overrides arrive as separate items with `recurringEventId`
  and `originalStartTime`; they are stored as-is and resolved during expansion.

## Microsoft Graph

### 1. Register an Entra application

1. Entra admin center (or Azure portal) > App registrations > New registration.
   Name it, and under "Supported account types" pick what matches the household
   (personal Microsoft accounts, work/school, or both).
2. Note the **Application (client) ID** and the **Directory (tenant) ID**.
3. Add the redirect URI `http://127.0.0.1/callback`. Concordia signs in
   through `http://127.0.0.1:<random port>/callback`, and Entra ignores the
   port for loopback addresses but matches the host and path exactly, so
   register `127.0.0.1`, not `localhost`. The portal's redirect URI box refuses an
   `http` loopback address, so add it in **Manifest**: under `publicClient`,
   set `"redirectUris": ["http://127.0.0.1/callback"]` (in the older manifest
   format, add `{"url": "http://127.0.0.1/callback", "type": "InstalledClient"}`
   to `replyUrlsWithType`) and save. Then under **Authentication**, confirm it
   is listed under Mobile and desktop applications and set "Allow public
   client flows" to Yes.
4. API permissions > Add a permission > Microsoft Graph > Delegated >
   **Calendars.Read**. Grant it. `offline_access` is requested automatically
   for the refresh token.

No client secret is created: this is a public client and authenticates with
PKCE.

### 2. Configure

```toml
[ms-graph]
client_id = "<application-client-id>"
tenant    = "<directory-tenant-id>"   # or "common" / "organizations" / "consumers"

[[account]]
person    = "alex"
provider  = "ms-graph"
email     = "alex@example.com"
calendars = ["Calendar"]
```

Use `tenant = "consumers"` for an app registered for personal Microsoft
accounts only.

### 3. Authorize and sync

```
concordiad auth ms-graph --account alex@example.com
concordiad sync-once     --account alex@example.com
```

Same flow as Google: a URL to open, a loopback listener catches the redirect,
the signed-in account is checked against `email` (the owner address of its
default calendar), the token lands in
`<state-dir>/tokens/ms-graph-<email slug>.json` (0600), and the account's
calendars are listed. If the same email is also a Google account in config,
add `--provider ms-graph` to `sync-once`.

### Notes and traps

- `/me/calendars/{id}/calendarView/delta`. `calendarView` expands recurrences
  server-side, so Concordia stores the individual occurrences and never runs
  the local RRULE expander for Graph events.
- The delta sends each recurring occurrence with only its id, times, and
  `seriesMasterId`; the title, location, categories, and all-day flag are on
  the series master. Concordia copies those onto each occurrence (fetching the
  master with a GET when it is not in the same delta) and never stores the
  master itself. When an incremental delta reports an edited master, its
  occurrences in the window are re-read from `/me/events/{id}/instances`.
- The delta cursor is the `$deltatoken` from the final `@odata.deltaLink`.
- A `410` (`syncStateNotFound`) means the token is stale: Concordia clears it
  and does a full `calendarView/delta` over the window automatically.
- `@removed` items and `isCancelled` events become tombstones.
- The `startDateTime`/`endDateTime` range is fixed when the first delta token
  is issued, and later deltas never leave it. The periodic full sync is what
  moves Graph's range forward.
- Times are requested with `Prefer: outlook.timezone="UTC"` and stored as UTC
  instants. Graph occurrences are never re-expanded, so the original zone name
  is not retained.
- Graph throttles per mailbox; `429`/`503` honor `Retry-After` exactly. A wait
  of up to two minutes is slept through inside the sync call. A longer one, or
  one that persists past five retries, pauses every calendar on that account
  until the full `Retry-After` has elapsed.

## iCloud

iCloud is read over CalDAV with an app-specific password. There is no app to
register and no client secret.

### 1. Create an app-specific password

App-specific passwords need two-factor authentication on the Apple Account.

1. Sign in at account.apple.com.
2. Sign-In and Security > App-Specific Passwords > Generate an app-specific
   password. Give it a label such as `Concordia`.
3. Keep the window open: Apple shows the password once, as four groups of
   four letters (`xxxx-xxxx-xxxx-xxxx`). It goes straight into
   `concordiad auth icloud` in step 3 and nowhere else.

An account can hold up to 25 app-specific passwords, and each can be revoked
on its own from the same page. Changing or resetting the Apple Account
password revokes all of them: sync then fails with "credentials rejected" and
the account needs step 3 again with a new one.

The password is not limited to calendars. It opens the whole account (mail,
contacts, calendars, with write access), and Apple has no read-only kind.
Concordia itself only reads: every request goes through a transport that
refuses any method other than `PROPFIND` and `REPORT`, and any host outside
the endpoint's domain, before anything is sent. The stored password is as
sensitive as the account, so keep the `tokens/` directory out of any backup
set and readable only by the service user.

### 2. Configure

```toml
[[account]]
person    = "sam"
provider  = "icloud"
email     = "sam@example.com"   # the Apple Account email
calendars = ["Home", "Family"]
```

`email` is the Apple Account's email, which is also the CalDAV username. No
`[icloud]` section is needed. `[icloud] endpoint` exists only to point
Concordia at a local test server; it must be `https`, or `http` to a loopback
address.

### 3. Sign in

```
concordiad auth icloud --account sam@example.com
```

The command asks for the app-specific password without echoing it, then:

1. signs in at `caldav.icloud.com` and finds the account's calendar home,
2. lists the account's calendars,
3. only if both worked, writes the password to
   `<state-dir>/tokens/icloud-<email slug>.json` with 0600 perms,
4. prints every calendar with its id, marked included or not included, and
   records the included ones in the database.

A wrong password, or the Apple Account password instead of an app-specific
one, is rejected and nothing is saved. The prompt needs a terminal and
refuses a password piped in, so over SSH use `ssh -t`. There is no browser
step, so none of the callback handling Google and Microsoft need applies.

To replace the password (for example after an Apple Account password change),
run the same command again. Once iCloud has rejected the old one, the running
daemon reloads the stored password at its next sync, so no restart is needed.

### 4. Sync

```
concordiad sync-once --account sam@example.com
```

The first sync of a calendar reads its sync token, then fetches every event
with an instance in the window. Later syncs fetch only what changed since the
token.

### Notes and traps

- Discovery starts at `caldav.icloud.com`, which names the account's
  partition host (`pNN-caldav.icloud.com`) as its calendar home. A calendar's
  id is its path on that host (`/<number>/calendars/<id>/`), not the full
  URL, so it does not change if Apple moves the account to another partition.
- Only calendars that can hold events are listed. Reminders lists are
  skipped. Subscribed calendars (holidays, sports, any `webcal` subscription
  added in Calendar) are not CalDAV calendars and are never listed: subscribe
  to their URL in the client directly.
- Deltas use the `sync-collection` REPORT. iCloud refuses a token it no
  longer accepts with `403` and `<valid-sync-token/>`, and Concordia then does
  a full window resync automatically. A truncated result (`507` on the
  collection) is continued from the token it returns.
- Changed events are fetched in batches with `calendar-multiget`. One deleted
  between the change report and the fetch is treated as deleted.
- One iCloud event file holds a recurring series and all its single-instance
  edits ("this event only"). Concordia stores the series and each edit as
  separate rows that share the file's id. Deleting the series removes them
  all, and undoing an edit in Calendar removes its row at the next sync.
- iCloud sends standard IANA time zone names with full `VTIMEZONE`
  definitions. Concordia keeps the zone name so repeating events stay
  correct across DST. A non-standard `TZID` is mapped to an IANA zone where
  possible (from the `TZID`, the definition's `X-LIC-LOCATION`, or a trailing
  `Area/City`), and only otherwise read at the definition's fixed standard
  offset.
- `503` or `429` honor `Retry-After` exactly, the same as Graph: a wait of up
  to two minutes is slept through, a longer one pauses the account until it
  has elapsed.
