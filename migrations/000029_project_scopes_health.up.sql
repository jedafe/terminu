-- Ref: .teos/schemas/MIGRATION-ORDER.md #23/#24,
-- .teos/sections/16-project-os.md
-- Human-assigned informational coordination plus bounded deterministic
-- scan history. Neither table stores canonical repository truth.
CREATE TABLE project_scopes (
    id           TEXT PRIMARY KEY,
    project_id   TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    task_ref     TEXT NOT NULL DEFAULT '' CHECK(length(task_ref) <= 256),
    scope_text   TEXT NOT NULL DEFAULT '' CHECK(length(scope_text) <= 2048),
    paths_json   TEXT NOT NULL DEFAULT '[]',
    status       TEXT NOT NULL DEFAULT 'active'
                 CHECK(status IN ('active','completed','cancelled')),
    declared_by  TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    completed_at TEXT
);
CREATE UNIQUE INDEX uq_project_scope_active
    ON project_scopes(project_id, session_id) WHERE status = 'active';
CREATE INDEX idx_project_scopes_project_status ON project_scopes(project_id, status);
CREATE INDEX idx_project_scopes_session ON project_scopes(session_id);

CREATE TABLE project_health_runs (
    id            TEXT PRIMARY KEY,
    project_id    TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    trigger_kind  TEXT NOT NULL CHECK(trigger_kind IN ('manual','view_open')),
    state         TEXT NOT NULL CHECK(state IN ('running','done','error')),
    file_count    INTEGER NOT NULL DEFAULT 0 CHECK(file_count >= 0),
    byte_count    INTEGER NOT NULL DEFAULT 0 CHECK(byte_count >= 0),
    capped        INTEGER NOT NULL DEFAULT 0 CHECK(capped IN (0,1)),
    findings_json TEXT NOT NULL DEFAULT '[]',
    repair_prompt TEXT NOT NULL DEFAULT '',
    error         TEXT NOT NULL DEFAULT '',
    started_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    finished_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX idx_project_health_project_time ON project_health_runs(project_id, started_at DESC);
