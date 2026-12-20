-- Ref: .teos/sections/07-file-manager.md - transfer byte-truth evidence.
-- Operation spelling and dedupe spelling are distinct truths: remote posix
-- symlink semantics mean /a/c/../b is not necessarily /a/b, yet the two
-- spellings must share one conservative dedupe key because they usually are
-- one file. Upload integrity is the durable hash-chain state that lets a
-- positional upload prove its destination bytes at completion. Download
-- source identity is the best provider version evidence across ranged
-- resume requests.
ALTER TABLE file_transfers ADD COLUMN key_path TEXT NOT NULL DEFAULT '';
ALTER TABLE file_transfers ADD COLUMN upload_integrity TEXT NOT NULL DEFAULT '';
ALTER TABLE file_transfers ADD COLUMN source_identity TEXT NOT NULL DEFAULT '';
UPDATE file_transfers SET key_path = path WHERE key_path = '';

-- Pre-migration upload rows carry no integrity evidence, and bytes without
-- evidence can never be verified — resuming one would splice unprovable
-- content into a completion the new engine certifies as byte-exact. The
-- honest migration restarts them: partial cursors reset to zero, so a
-- retried pre-migration upload re-uploads cleanly rather than inheriting
-- bytes it cannot vouch for. Done rows are untouched history, and downloads
-- re-validate their source at stream time regardless.
UPDATE file_transfers SET completed_bytes = 0
WHERE direction = 'upload' AND state != 'done';

DROP INDEX idx_file_transfers_live_target;
CREATE UNIQUE INDEX idx_file_transfers_live_target ON file_transfers(instance, direction, key_path)
    WHERE state IN ('queued','active') AND direction = 'upload';
