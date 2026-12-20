-- Ref: .teos/sections/07-file-manager.md - file-manager queue/bookmark queries.
-- ASCII-only per sqlite-migration-naming.md (sqlc byte-offset alignment).

-- name: CreateFileBookmark :one
INSERT INTO file_bookmarks (id, instance, path, label, position)
VALUES (?, ?, ?, ?, ?)
RETURNING *;

-- name: ListFileBookmarks :many
SELECT * FROM file_bookmarks ORDER BY position, created_at;

-- name: ListFileBookmarksByInstance :many
SELECT * FROM file_bookmarks WHERE instance = ? ORDER BY position, created_at;

-- name: DeleteFileBookmark :execrows
-- Honest absence: zero rows means the bookmark never existed and the
-- client-facing answer is bookmark_not_found, never a lying success.
DELETE FROM file_bookmarks WHERE id = ?;

-- name: CreateFileTransfer :one
INSERT INTO file_transfers (id, instance, direction, path, key_path, total_bytes, upload_integrity, source_identity, created_by)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetFileTransfer :one
SELECT * FROM file_transfers WHERE id = ?;

-- name: ListFileTransfers :many
SELECT * FROM file_transfers ORDER BY created_at DESC;

-- name: CountLiveFileTransfersByTarget :one
-- The mutation-interleaving guard: direct writes/renames/deletes must
-- not interleave with a live chunked UPLOAD of the same target - the
-- byte-salad shape the unique index prevents transfer-vs-transfer
-- applies exactly the same transfer-vs-direct. Downloads are deliberately
-- absent: a download never writes its target, and source mutation during
-- one is detected honestly by the row's identity validation - blocking
-- legitimate edits for the duration of a read would over-confine the
-- operator for no byte-truth benefit.
SELECT COUNT(*) FROM file_transfers
WHERE instance = ? AND key_path = ? AND state IN ('queued','active') AND direction = 'upload';

-- name: ListLiveFileTransfers :many
-- The engine's recovery read: work that was live across a restart is
-- interrupted truth, never silently resumed - recovery re-queues it as
-- a new honest generation.
SELECT * FROM file_transfers WHERE state IN ('queued','active') ORDER BY created_at;

-- name: ActivateFileTransfer :execrows
-- queued -> active is the only legal activation edge; zero rows means a
-- concurrent cancel/state change won and the engine must drop the work.
UPDATE file_transfers SET state = 'active',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND generation = ? AND state = 'queued';

-- name: UpdateFileTransferProgress :exec
-- Byte truth only: completed/total as the engine measured them, never
-- client-reported progress.
UPDATE file_transfers SET completed_bytes = ?, total_bytes = ?,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND generation = ? AND state = 'active';

-- name: UpdateFileTransferUploadProgress :exec
-- Upload byte truth plus the durable hash-chain state. The chain is what
-- lets completion verify that externally mutated destination bytes never
-- masquerade as the uploaded image.
UPDATE file_transfers SET completed_bytes = ?, total_bytes = ?, upload_integrity = ?,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND generation = ? AND state = 'active';

-- name: FinishFileTransfer :execrows
-- Terminal transition for the live generation; zero rows means the row
-- moved on (cancel/retry) and the engine's completion is superseded.
UPDATE file_transfers SET state = ?, error = ?,
    completed_bytes = ?, total_bytes = ?,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND generation = ? AND state IN ('queued','active');

-- name: CancelFileTransfer :execrows
-- Cancel is terminal for the generation and valid only from live states;
-- cancelling finished work conflicts honestly as transfer_conflict.
UPDATE file_transfers SET state = 'cancelled',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND generation = ? AND state IN ('queued','active');

-- name: RetryFileTransfer :execrows
-- Retry opens a new generation of the same row id - never a state
-- regression: terminal error/cancelled is the only legal source, the
-- byte cursor carries forward as the resume truth, and error text
-- clears because the new generation has not failed yet.
UPDATE file_transfers SET state = 'queued', generation = generation + 1,
    error = '', updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND state IN ('error','cancelled');

-- name: PruneTerminalFileTransfers :execrows
-- Bounded queue history: terminal rows age out so the table does not
-- grow without limit; the audit log remains the permanent evidence.
DELETE FROM file_transfers WHERE state IN ('done','error','cancelled')
    AND updated_at < ?;
