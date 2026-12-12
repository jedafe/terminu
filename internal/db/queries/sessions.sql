-- name: CreateSession :exec
INSERT INTO sessions (id, name, target_kind, target_id, cwd, shell, state, workspace_id, cols, rows, tool, argv)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetSession :one
SELECT id, name, target_kind, target_id, cwd, shell, state, exit_code,
       workspace_id, cols, rows, created_at, detached_at, ended_at, tool, argv
FROM sessions WHERE id = ?;

-- name: ListSessions :many
SELECT id, name, target_kind, target_id, cwd, shell, state, exit_code,
       workspace_id, cols, rows, created_at, detached_at, ended_at, tool, argv
FROM sessions ORDER BY created_at DESC;

-- name: UpdateSessionState :exec
UPDATE sessions SET state = ? WHERE id = ?;

-- name: UpdateSessionStateLive :execrows
-- Terminal states are absorbing (sections/03): a detection scan in
-- flight across the death boundary must never resurrect a finished row,
-- so detected transitions refuse to write once the row is terminal
-- (ended_at is set on every terminal path). Rows-affected is the
-- contract: 0 means absorbed - no log entry, no memory write, no emit.
-- Exit paths use the unconditional query above; the death transition
-- must always land. NOTE: comments in .sql files must stay ASCII-only -
-- sqlc's sqlite engine misaligns byte offsets on multi-byte runes and
-- silently truncates every following query (sqlc-dev/sqlc#4372).
UPDATE sessions SET state = ?
WHERE id = ? AND ended_at IS NULL;

-- name: UpdateSessionExit :exec
UPDATE sessions SET state = ?, exit_code = ?, ended_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: UpdateSessionDetached :exec
UPDATE sessions SET detached_at = ? WHERE id = ?;

-- name: UpdateSessionName :exec
UPDATE sessions SET name = ? WHERE id = ?;

-- name: MarkLiveSessionsEnded :exec
UPDATE sessions SET state = 'ended', ended_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE state IN ('starting','working','waiting-for-input','undetectable');

-- name: DeleteSession :exec
DELETE FROM sessions WHERE id = ?;

-- name: DeleteFinishedSessions :execrows
-- Finished = process is gone; the row is only a log record.
DELETE FROM sessions WHERE state IN ('done', 'error', 'ended');

-- name: LogSessionState :exec
INSERT INTO session_state_log (session_id, state, kind, confidence, evidence)
VALUES (?, ?, ?, ?, ?);

-- name: DeleteSessionLog :exec
-- Purge only the transition history; the session row + scrollback stay.
DELETE FROM session_state_log WHERE session_id = ?;

-- name: CountLiveSessions :one
SELECT COUNT(*) FROM sessions
WHERE state IN ('starting','working','waiting-for-input','undetectable');

-- name: ListEndedAgentSessions :many
-- Done/error agent rows from the last hour - the agent registry's
-- terminal tail (section 05 ordering: waiting -> working -> done/error recent).
SELECT id, name, target_kind, target_id, cwd, shell, state, exit_code,
       workspace_id, cols, rows, created_at, detached_at, ended_at, tool, argv
FROM sessions
WHERE tool != '' AND state IN ('done','error')
  AND ended_at > strftime('%Y-%m-%dT%H:%M:%fZ','now','-1 hour')
ORDER BY ended_at DESC LIMIT 20;

-- name: SetSessionToolIfEmpty :exec
-- Detection-bound agents claim the row's tool on first bind - prebound
-- launch-profile tools win (the guard), and the row keeps its first
-- agent even if fg later moves on: the registry tail asks "was this an
-- agent session", not "which agent ran last".
UPDATE sessions SET tool = ? WHERE id = ? AND tool = '';
