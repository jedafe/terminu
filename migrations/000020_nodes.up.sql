-- Ref: .teos/schemas/MIGRATION-ORDER.md #20, .teos/sections/15-remote-node-daemon.md
-- Enrolled node identity. Current key/version, pending rotation key/
-- version/nonce, and highest-issued key version are DISTINCT columns -
-- conflating them reintroduces the rotation crash/lockout ambiguity.
-- Reachability is a derived projection (channel state + revocation +
-- boot grace), never a stored contradiction. Reported host/build facts
-- are node-reported operational metadata, never authorization proof.
CREATE TABLE nodes (
    id               TEXT PRIMARY KEY,
    enrollment_id    TEXT REFERENCES node_enrollments(id),
    display_name     TEXT NOT NULL DEFAULT '',
    public_key       TEXT NOT NULL,
    key_fingerprint  TEXT NOT NULL,
    key_version      INTEGER NOT NULL DEFAULT 1,
    highest_key_version INTEGER NOT NULL DEFAULT 1,
    pending_public_key      TEXT,
    pending_key_fingerprint TEXT,
    pending_key_version     INTEGER,
    pending_key_nonce       TEXT,
    revoked_at       TEXT,
    revoke_reason    TEXT NOT NULL DEFAULT '',
    hostname         TEXT NOT NULL DEFAULT '',
    os_user          TEXT NOT NULL DEFAULT '',
    boot_id          TEXT NOT NULL DEFAULT '',
    build_version    TEXT NOT NULL DEFAULT '',
    goos             TEXT NOT NULL DEFAULT '',
    goarch           TEXT NOT NULL DEFAULT '',
    control_proto_min INTEGER NOT NULL DEFAULT 0,
    control_proto_max INTEGER NOT NULL DEFAULT 0,
    host_proto_min   INTEGER NOT NULL DEFAULT 0,
    host_proto_max   INTEGER NOT NULL DEFAULT 0,
    install_mode     TEXT NOT NULL DEFAULT '',
    tls_mode         TEXT NOT NULL DEFAULT '',
    central_url      TEXT NOT NULL DEFAULT '',
    enrolled_at      TEXT NOT NULL,
    last_seen_at     TEXT,
    last_conn_id     TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
    updated_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
