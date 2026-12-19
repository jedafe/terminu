DROP INDEX idx_file_transfers_live_target;
CREATE UNIQUE INDEX idx_file_transfers_live_target ON file_transfers(instance, direction, path)
    WHERE state IN ('queued','active');
