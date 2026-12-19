-- Ref: .teos/sections/07-file-manager.md - live-target uniqueness corrected.
-- The 000024 index treated downloads with the paranoia uploads need, but
-- the byte-interleaving argument only applies to writers: two downloads
-- of the same object corrupt nothing, and the UI creates a fresh row per
-- download click, so the over-broad index surfaced as spurious conflicts.
-- Uploads remain strictly one-live-per-target at the storage layer.
DROP INDEX idx_file_transfers_live_target;
CREATE UNIQUE INDEX idx_file_transfers_live_target ON file_transfers(instance, direction, path)
    WHERE state IN ('queued','active') AND direction = 'upload';
