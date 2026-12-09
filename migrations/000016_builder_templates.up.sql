-- Ref: .teos/schemas/MIGRATION-ORDER.md #18, .teos/sections/14
-- Prompt skeletons and saved values. Assembly remains deterministic and
-- non-executing; these rows are plaintext data, never a secret store.
CREATE TABLE builder_templates (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    pack          TEXT NOT NULL,
    "key"         TEXT NOT NULL,
    name          TEXT NOT NULL,
    description   TEXT NOT NULL DEFAULT '',
    skeleton      TEXT NOT NULL,
    values_json   TEXT NOT NULL DEFAULT '{}',
    sort          INTEGER NOT NULL DEFAULT 0,
    enabled       INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
    origin        TEXT NOT NULL DEFAULT 'custom' CHECK(origin IN ('seed','custom')),
    seed_version  INTEGER NOT NULL DEFAULT 0,
    customized_at TEXT,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    UNIQUE(pack, "key")
);
CREATE INDEX idx_builder_templates_enabled_order ON builder_templates(enabled, pack, sort, "key");
