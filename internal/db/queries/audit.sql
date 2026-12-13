-- name: WriteAudit :exec
INSERT INTO audit_log (actor, actor_id, action, target, argv, result) VALUES (?, ?, ?, ?, ?, ?);

-- name: ListAudit :many
SELECT id, actor, actor_id, action, target, argv, result, at
FROM audit_log ORDER BY id DESC LIMIT ?;

-- name: PruneProbeAudit :execrows
-- Retention carve-out per section 09: ok and started rows of one named
-- daemon-probe class older than the cutoff are deletable. Error rows
-- carry real information and are never pruned; neither are operator
-- actions, other classes, or the prune evidence rows themselves.
DELETE FROM audit_log
WHERE action = ? AND (result = 'ok' OR result = 'started') AND at < ?;
