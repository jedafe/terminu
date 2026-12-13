-- name: WriteAudit :exec
INSERT INTO audit_log (actor, actor_id, action, target, argv, result) VALUES (?, ?, ?, ?, ?, ?);

-- name: ListAudit :many
SELECT id, actor, actor_id, action, target, argv, result, at
FROM audit_log ORDER BY id DESC LIMIT ?;

-- name: PruneProbeAuditOK :execrows
-- Retention carve-out per section 09: ok rows of one named daemon-probe
-- class older than the cutoff are deletable. Error rows carry real
-- information and are never pruned; neither are operator actions,
-- other classes, or the prune evidence rows themselves.
DELETE FROM audit_log
WHERE action = ? AND result = 'ok' AND at < ?;

-- name: PruneProbeAuditStarted :execrows
-- Same carve-out for started rows, with a completion grace: brokered
-- pairs finish within milliseconds, so a started row beyond
-- cutoff+grace guarantees its completed outcome is also beyond cutoff
-- -- completed pairs prune atomically, never split at the boundary.
-- Orphaned started rows (crash mid-probe) prune with the same delay,
-- which section 09 sanctions for this class.
DELETE FROM audit_log
WHERE action = ? AND result = 'started' AND at < ?;
