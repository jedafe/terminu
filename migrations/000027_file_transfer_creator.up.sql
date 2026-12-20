-- Ref: .teos/sections/07-file-manager.md - transfer ownership and the
-- pre-migration download verdict. created_by is durable ownership truth:
-- control acts enforce creator-or-admin, and the binding must survive
-- restart and audit review rather than living in session memory.
ALTER TABLE file_transfers ADD COLUMN created_by TEXT NOT NULL DEFAULT '';

-- Pre-migration download rows carry no source-version evidence, and their
-- partial bytes live in the CLIENT — a server-side cursor reset cannot
-- recall them, and resuming without evidence would splice bytes from two
-- versions of the file into one deliverable. Unlike uploads (whose partial
-- bytes are server-side and restartable), the only honest shape is terminal
-- refusal: the operator recreates the transfer under the byte-truth regime
-- and every byte streams with validation. Terminal rows are untouched
-- history; rows created post-000026 all carry evidence by construction.
UPDATE file_transfers
SET state = 'error',
    error = 'pre-migration download cannot be byte-verified — restart the transfer',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE direction = 'download'
  AND state IN ('queued','active')
  AND source_identity = '';
