-- Ref: .teos/schemas/MIGRATION-ORDER.md #19, .teos/sections/15-remote-node-daemon.md
-- Enrollment binding state. The secret lives only in the minted bundle;
-- this table stores its SHA256 digest for constant-time comparison at
-- consumption. Rows are revoked/consumed, never hard-deleted - node rows
-- carry nullable provenance back to the enrollment that created them.
CREATE TABLE node_enrollments (
    id               TEXT PRIMARY KEY,
    candidate_node_id TEXT NOT NULL,
    central_url      TEXT NOT NULL,
    secret_digest    TEXT NOT NULL,
    tls_mode         TEXT NOT NULL CHECK(tls_mode IN ('webpki','ca','pin')),
    tls_ca_pem       TEXT,
    tls_spki_sha256  TEXT,
    delivery         TEXT NOT NULL CHECK(delivery IN ('manual','ssh_bootstrap')),
    created_by       TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    expires_at       TEXT NOT NULL,
    revoked_at       TEXT,
    consumed_at      TEXT,
    consumed_public_key     TEXT,
    consumed_key_version  INTEGER,
    consumed_key_fingerprint TEXT,
    CHECK ((tls_mode = 'ca') = (tls_ca_pem IS NOT NULL)),
    CHECK ((tls_mode = 'pin') = (tls_spki_sha256 IS NOT NULL))
);
CREATE INDEX idx_node_enrollments_candidate ON node_enrollments(candidate_node_id);
