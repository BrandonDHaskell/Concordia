-- A CalDAV resource holds a recurring master and its overrides under one href,
-- so several event rows can share a remote id. Rows stay unique on
-- (calendar_id, uid, recurrence_id); remote_id keeps a plain index for
-- tombstone lookups.
DROP INDEX idx_events_calendar_remote;

CREATE INDEX idx_events_calendar_remote_id
  ON events (calendar_id, remote_id) WHERE remote_id != '';
