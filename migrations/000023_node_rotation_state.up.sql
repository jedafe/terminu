-- Ref: .teos/schemas/MIGRATION-ORDER.md, .teos/sections/15-remote-node-daemon.md
-- Rotation crash recovery resumes only at the boundary durable state
-- proves: requested/verified/commit_in_progress are distinct recovery
-- semantics, so the boundary itself must be durable — in-memory progress
-- would reconstruct intent as fact after a central restart.
ALTER TABLE nodes ADD COLUMN pending_key_state TEXT NOT NULL DEFAULT ''
    CHECK(pending_key_state IN ('','requested','verified','commit_in_progress'));
