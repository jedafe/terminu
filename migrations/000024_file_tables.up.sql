-- Ref: .teos/schemas/MIGRATION-ORDER.md #12/#13, .teos/sections/07-file-manager.md
-- File-manager tables. file_bookmarks is operator preference data - no
-- world-mutation truth. file_transfers is the durable transfer queue:
-- resume cursors are server-side byte truth, total_bytes is nullable
-- until honestly stat'd (never invented), and retry opens a new
-- generation of the same row id rather than regressing state - a
-- terminal state is terminal for its generation, so crash recovery can
-- never mistake revived work for continuous progress.
CREATE TABLE file_bookmarks (
    id          TEXT PRIMARY KEY,
    instance    TEXT NOT NULL,
    path        TEXT NOT NULL,
    label       TEXT NOT NULL DEFAULT '',
    position    INTEGER NOT NULL DEFAULT 0,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    UNIQUE(instance, path)
);
CREATE INDEX idx_file_bookmarks_instance ON file_bookmarks(instance);

CREATE TABLE file_transfers (
    id              TEXT PRIMARY KEY,
    instance        TEXT NOT NULL,
    direction       TEXT NOT NULL CHECK(direction IN ('upload','download')),
    path            TEXT NOT NULL,
    total_bytes     INTEGER,
    completed_bytes INTEGER NOT NULL DEFAULT 0 CHECK(completed_bytes >= 0),
    state           TEXT NOT NULL DEFAULT 'queued' CHECK(state IN ('queued','active','done','error','cancelled')),
    generation      INTEGER NOT NULL DEFAULT 1 CHECK(generation >= 1),
    error           TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at      TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
-- The engine's work queue read: live states only, never the terminal history.
CREATE INDEX idx_file_transfers_live ON file_transfers(state) WHERE state IN ('queued','active');
-- Two live transfers against the same target are corruption, not
-- parallelism: offset-addressed chunks from independent engines would
-- interleave into byte salad. The partial unique index makes the overlap
-- impossible at the storage layer rather than trusting engine discipline.
CREATE UNIQUE INDEX idx_file_transfers_live_target ON file_transfers(instance, direction, path)
    WHERE state IN ('queued','active');
