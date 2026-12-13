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
-- Same carve-out for started rows at the SAME cutoff as outcomes.
-- A pair's rows are written milliseconds apart, so one shared cutoff
-- splits a pair only when the line lands inside that millisecond gap
-- -- effectively never -- and when it does the started row prunes first
-- because it is always the older one, leaving the self-describing ok
-- row. The harmful direction, a lone started row reading as a hang,
-- cannot be produced by pruning. Orphaned started rows (crash
-- mid-probe) prune at the same cutoff, which section 09 sanctions.
DELETE FROM audit_log
WHERE action = ? AND result = 'started' AND at < ?;
