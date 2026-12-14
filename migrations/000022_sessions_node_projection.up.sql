-- Ref: .teos/schemas/MIGRATION-ORDER.md (implementation-migration note),
-- .teos/sections/15-remote-node-daemon.md - §03-owned minimum projection
-- compatibility for node targets. Positions and uncertainty metadata
-- only, never input payload bytes; output cursors are deliberately
-- memory-only because central restart re-checkpoints from snapshots.
-- Reachability is derived at projection time and stays out of storage.
ALTER TABLE sessions ADD COLUMN process_truth_at TEXT;
ALTER TABLE sessions ADD COLUMN generation_key TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN generation_instance TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN input_epoch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN input_highwater INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN input_final_through INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN input_evicted_through INTEGER;
