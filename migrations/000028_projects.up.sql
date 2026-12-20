-- Ref: .teos/schemas/MIGRATION-ORDER.md #22, .teos/sections/16-project-os.md
-- Project OS grouping records. Repository canon is not stored here; these
-- columns are operational metadata over one confined local root.
CREATE TABLE projects (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL CHECK(length(trim(name)) > 0 AND length(name) <= 128),
    purpose      TEXT NOT NULL DEFAULT '' CHECK(length(purpose) <= 2048),
    stage        TEXT NOT NULL DEFAULT 'uncertain'
                 CHECK(stage IN ('idea','build','operating','maintenance','uncertain')),
    repo_state   TEXT NOT NULL DEFAULT 'uncertain'
                 CHECK(repo_state IN ('greenfield','brownfield','damaged','uncertain')),
    rigor        TEXT NOT NULL DEFAULT 'standard'
                 CHECK(rigor IN ('lite','standard','deep')),
    corpus_dir   TEXT NOT NULL DEFAULT '.project-os'
                 CHECK(length(corpus_dir) BETWEEN 2 AND 128 AND corpus_dir LIKE '.%' AND corpus_dir NOT LIKE '%/%'),
    instance     TEXT NOT NULL DEFAULT 'local' CHECK(instance = 'local'),
    root_path    TEXT NOT NULL CHECK(length(root_path) <= 4096),
    root_key     TEXT NOT NULL UNIQUE CHECK(length(root_key) <= 4096),
    stack_json   TEXT NOT NULL DEFAULT '{}',
    agents_json  TEXT NOT NULL DEFAULT '[]',
    surfaces_json TEXT NOT NULL DEFAULT '[]',
    bridges_json TEXT NOT NULL DEFAULT '[]',
    created_by   TEXT NOT NULL DEFAULT '',
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE INDEX idx_projects_name ON projects(name);
