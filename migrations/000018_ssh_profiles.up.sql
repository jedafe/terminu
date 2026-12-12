-- Ref: .teos/schemas/MIGRATION-ORDER.md #11, .teos/sections/08-infrastructure-view.md
-- Saved SSH targets. Secrets never live in a column — secret_ref is an
-- opaque id resolved through the encrypted secret store (§09) at connect
-- time and nowhere else. Presence/absence of secret_ref is the only
-- secret-shaped fact this table may express.
CREATE TABLE ssh_profiles (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    name          TEXT NOT NULL UNIQUE,
    host          TEXT NOT NULL,
    port          INTEGER NOT NULL DEFAULT 22 CHECK(port BETWEEN 1 AND 65535),
    user          TEXT NOT NULL,
    auth_kind     TEXT NOT NULL CHECK(auth_kind IN ('key','agent','password')),
    secret_ref    TEXT,
    shell         TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    CHECK ((auth_kind = 'agent') = (secret_ref IS NULL))
);
