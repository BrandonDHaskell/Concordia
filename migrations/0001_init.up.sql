-- v1.0 baseline schema. Later changes are new numbered files from 0002 on;
-- never edit this one, since installs record it by name and skip it.
--
-- Foreign keys, WAL, and busy_timeout are set per-connection in internal/store,
-- not here: PRAGMA foreign_keys is a no-op inside a transaction.

CREATE TABLE accounts (
  id             INTEGER PRIMARY KEY,
  person         TEXT NOT NULL,
  provider       TEXT NOT NULL,
  display_name   TEXT NOT NULL,
  credential_ref TEXT NOT NULL,
  enabled        INTEGER NOT NULL DEFAULT 1
);

-- credential_ref names an account's token file and is its stable identity
-- across config reloads, so upserts key on it.
CREATE UNIQUE INDEX idx_accounts_credential_ref ON accounts (credential_ref);

CREATE TABLE calendars (
  id           INTEGER PRIMARY KEY,
  account_id   INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  remote_id    TEXT NOT NULL,
  display_name TEXT NOT NULL,
  sync_token   TEXT,
  last_sync_at TEXT,
  last_error   TEXT,
  redact       INTEGER NOT NULL DEFAULT 0,
  enabled      INTEGER NOT NULL DEFAULT 1,
  UNIQUE(account_id, remote_id)
);

-- remote_id is the provider's opaque per-calendar id for the item a tombstone
-- names, distinct from the iCalUID in uid (shared by a recurring master and its
-- overrides). A CalDAV resource holds a master and its overrides under one
-- href, so several rows can share a remote_id; rows stay unique on
-- (calendar_id, uid, recurrence_id).
--
-- source_tags holds the tags normalize assigns from provider labels (Google
-- colorId, Outlook categories) as a JSON array of strings, so they survive to
-- the rules pass, which re-loads events from this table.
--
-- remote_id and source_tags are last because they were added by ALTER TABLE
-- before this baseline; keeping the order keeps fresh installs identical to
-- upgraded ones.
CREATE TABLE events (
  id            INTEGER PRIMARY KEY,
  calendar_id   INTEGER NOT NULL REFERENCES calendars(id) ON DELETE CASCADE,
  uid           TEXT NOT NULL,
  recurrence_id TEXT,
  summary       TEXT,
  location      TEXT,
  dtstart       TEXT NOT NULL,
  dtend         TEXT,
  is_all_day    INTEGER NOT NULL DEFAULT 0,
  tzid          TEXT,
  rrule         TEXT,
  exdates       TEXT,
  status        TEXT,
  etag          TEXT,
  raw           BLOB,
  updated_at    TEXT NOT NULL,
  deleted_at    TEXT,
  remote_id     TEXT NOT NULL DEFAULT '',
  source_tags   TEXT NOT NULL DEFAULT '',
  UNIQUE(calendar_id, uid, recurrence_id)
);

CREATE INDEX idx_events_calendar_remote_id
  ON events (calendar_id, remote_id) WHERE remote_id != '';

CREATE TABLE occurrences (
  id          INTEGER PRIMARY KEY,
  event_id    INTEGER NOT NULL REFERENCES events(id) ON DELETE CASCADE,
  start_utc   TEXT NOT NULL,
  end_utc     TEXT NOT NULL,
  start_local TEXT NOT NULL,
  is_all_day  INTEGER NOT NULL DEFAULT 0,
  summary     TEXT,
  location    TEXT,
  owner       TEXT NOT NULL
);

CREATE INDEX idx_occ_range ON occurrences(start_utc, end_utc);
CREATE INDEX idx_occ_owner ON occurrences(owner, start_utc);

CREATE TABLE occurrence_tags (
  occurrence_id INTEGER NOT NULL REFERENCES occurrences(id) ON DELETE CASCADE,
  tag           TEXT NOT NULL,
  PRIMARY KEY (occurrence_id, tag)
);

CREATE TABLE views (
  name           TEXT PRIMARY KEY,
  predicate_json TEXT NOT NULL,
  kind           TEXT NOT NULL DEFAULT 'both'
);

-- change_seq counts committed syncs that changed stored events. The web view's
-- live update polls it: unlike PRAGMA data_version, it does not move when a
-- sync only records its token and time, and it is visible across processes,
-- so a "concordiad sync-once" run reaches the daemon's SSE clients.
CREATE TABLE change_seq (
  id  INTEGER PRIMARY KEY CHECK (id = 1),
  seq INTEGER NOT NULL
);

INSERT INTO change_seq (id, seq) VALUES (1, 0);
