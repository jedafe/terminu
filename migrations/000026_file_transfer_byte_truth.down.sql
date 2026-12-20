DROP INDEX idx_file_transfers_live_target;
CREATE UNIQUE INDEX idx_file_transfers_live_target ON file_transfers(instance, direction, path)
    WHERE state IN ('queued','active') AND direction = 'upload';
ALTER TABLE file_transfers DROP COLUMN source_identity;
ALTER TABLE file_transfers DROP COLUMN upload_integrity;
ALTER TABLE file_transfers DROP COLUMN key_path;
