-- change_seq counts committed syncs that changed stored events. The web view's
-- live update polls it: unlike PRAGMA data_version, it does not move when a
-- sync only records its token and time, and it is visible across processes,
-- so a "concordiad sync-once" run reaches the daemon's SSE clients.
CREATE TABLE change_seq (
  id  INTEGER PRIMARY KEY CHECK (id = 1),
  seq INTEGER NOT NULL
);

INSERT INTO change_seq (id, seq) VALUES (1, 0);
