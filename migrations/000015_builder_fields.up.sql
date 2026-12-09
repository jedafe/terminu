-- Ref: .teos/schemas/MIGRATION-ORDER.md #17, .teos/sections/14
-- Data-driven prompt-builder field definitions. Fixed field types are a
-- scope wall (ADR-011); workload-pack instances are rows, not frontend code.
CREATE TABLE builder_fields (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    pack          TEXT NOT NULL,
    "key"         TEXT NOT NULL,
    label         TEXT NOT NULL,
    type          TEXT NOT NULL CHECK(type IN ('select','chips','text','number','toggle')),
    help          TEXT NOT NULL DEFAULT '',
    options_json  TEXT NOT NULL DEFAULT '[]',
    fragment      TEXT NOT NULL DEFAULT '',
    default_json  TEXT,
    sort          INTEGER NOT NULL DEFAULT 0,
    enabled       INTEGER NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
    origin        TEXT NOT NULL DEFAULT 'custom' CHECK(origin IN ('seed','custom')),
    seed_version  INTEGER NOT NULL DEFAULT 0,
    customized_at TEXT,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    UNIQUE(pack, "key")
);
CREATE INDEX idx_builder_fields_enabled_order ON builder_fields(enabled, pack, sort, "key");
