-- Ref: .teos/schemas/MIGRATION-ORDER.md #21, .teos/sections/15-remote-node-daemon.md
-- Durable logical-operation record. Central intent/dispatch truth, never
-- proof of remote application by itself. node_id is nullable because
-- bootstrap validly precedes node existence; session_id is nullable and
-- cascades - spawn/terminate bookkeeping is part of the session's
-- operational context while permanent evidence stays in audit_log.
-- Assisted operations snapshot endpoint + host-key metadata as evidence,
-- never an FK to ssh_profiles.
CREATE TABLE node_ops (
    id             TEXT PRIMARY KEY,
    kind           TEXT NOT NULL CHECK(kind IN ('spawn','terminate','bootstrap','upgrade','uninstall')),
    state          TEXT NOT NULL CHECK(state IN ('queued','running','succeeded','failed','interrupted','superseded')),
    node_id        TEXT REFERENCES nodes(id),
    session_id     TEXT REFERENCES sessions(id) ON DELETE CASCADE,
    stage          TEXT NOT NULL DEFAULT '',
    failure_class  TEXT NOT NULL DEFAULT '',
    endpoint_host  TEXT NOT NULL DEFAULT '',
    endpoint_port  INTEGER,
    endpoint_user  TEXT NOT NULL DEFAULT '',
    host_key_fp    TEXT NOT NULL DEFAULT '',
    payload        TEXT NOT NULL DEFAULT '{}',
    created_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX idx_node_ops_session ON node_ops(session_id);
CREATE INDEX idx_node_ops_node ON node_ops(node_id);
CREATE INDEX idx_node_ops_open ON node_ops(state) WHERE state IN ('queued','running');
