-- name: CreateNodeEnrollment :one
INSERT INTO node_enrollments (id, candidate_node_id, central_url, secret_digest,
    tls_mode, tls_ca_pem, tls_spki_sha256, delivery, created_by, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetNodeEnrollment :one
SELECT * FROM node_enrollments WHERE id = ?;

-- name: ListNodeEnrollments :many
SELECT * FROM node_enrollments ORDER BY created_at DESC;

-- name: RevokeNodeEnrollment :execrows
-- Only an unconsumed enrollment is revocable through this path - a
-- consumed one conflicts honestly and never revokes the node identity.
UPDATE node_enrollments SET revoked_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND consumed_at IS NULL AND revoked_at IS NULL;

-- name: ConsumeNodeEnrollment :execrows
-- Atomic first consumption: the update commits in the same transaction
-- as the node-row insert; zero rows means already consumed/revoked and
-- the idempotent same-key retry rule decides instead.
UPDATE node_enrollments SET consumed_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    consumed_public_key = ?, consumed_key_version = ?, consumed_key_fingerprint = ?
WHERE id = ? AND consumed_at IS NULL AND revoked_at IS NULL;

-- name: CreateNode :exec
INSERT INTO nodes (id, enrollment_id, public_key, key_fingerprint, key_version,
    highest_key_version, hostname, os_user, boot_id, build_version, goos, goarch,
    control_proto_min, control_proto_max, host_proto_min, host_proto_max,
    tls_mode, central_url, enrolled_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetNode :one
SELECT * FROM nodes WHERE id = ?;

-- name: ListNodes :many
SELECT * FROM nodes ORDER BY created_at DESC;

-- name: UpdateNodeDisplayName :exec
UPDATE nodes SET display_name = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: UpdateNodeReportedFacts :exec
-- Node-reported operational metadata plus last-seen truth - display and
-- diagnosis only, never authorization proof.
UPDATE nodes SET hostname = ?, os_user = ?, boot_id = ?, build_version = ?,
    goos = ?, goarch = ?, install_mode = ?, last_seen_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    last_conn_id = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: TouchNodeLastSeen :exec
UPDATE nodes SET last_seen_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    last_conn_id = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: RevokeNode :execrows
UPDATE nodes SET revoked_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    revoke_reason = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND revoked_at IS NULL;

-- name: DeleteNode :exec
-- Application-gated forget - the route refuses while non-terminal
-- sessions, open operations, or reconciliation-needed enrollments
-- reference the identity; no cascade performs that cleanup silently.
DELETE FROM nodes WHERE id = ?;

-- name: AllocateNodeRotation :execrows
-- Durable allocation happens BEFORE rotate_key transmits - the monotonic
-- version is reserved even if central crashes before the node responds,
-- so a version is never reused across attempts. State enters `requested`;
-- key material is unknown until the verified response arrives.
UPDATE nodes SET pending_key_version = ?, pending_key_nonce = ?,
    pending_key_state = 'requested',
    highest_key_version = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND revoked_at IS NULL AND pending_key_state = '';

-- name: VerifyNodeRotation :execrows
-- The both-key transcript verification is recorded atomically with the
-- pending key material - a crash between them would otherwise lose which
-- public key the node proved possession of.
UPDATE nodes SET pending_public_key = ?, pending_key_fingerprint = ?,
    pending_key_state = 'verified', updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND pending_key_state = 'requested' AND pending_key_nonce = ?;

-- name: MarkRotationCommitInProgress :execrows
-- The point of no return: this durable mark commits BEFORE
-- rotate_key_commit transmits - after it, central never aborts, because
-- the node may already have activated.
UPDATE nodes SET pending_key_state = 'commit_in_progress',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND pending_key_state = 'verified' AND pending_key_nonce = ?;

-- name: PromoteNodeKey :execrows
-- Promotion: the pending key becomes current at its version and pending
-- state clears atomically - only the exact pending key authenticating
-- post-commit may promote, enforced by the conditional match.
UPDATE nodes SET public_key = pending_public_key,
    key_fingerprint = pending_key_fingerprint,
    key_version = pending_key_version,
    pending_public_key = NULL, pending_key_fingerprint = NULL,
    pending_key_version = NULL, pending_key_nonce = NULL, pending_key_state = '',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND pending_public_key IS NOT NULL AND pending_key_state = 'commit_in_progress';

-- name: AbortNodeRotation :exec
UPDATE nodes SET pending_public_key = NULL, pending_key_fingerprint = NULL,
    pending_key_version = NULL, pending_key_nonce = NULL, pending_key_state = '',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: CreateNodeOp :one
INSERT INTO node_ops (id, kind, state, node_id, session_id, stage,
    endpoint_host, endpoint_port, endpoint_user, host_key_fp, payload)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetNodeOp :one
SELECT * FROM node_ops WHERE id = ?;

-- name: ListNodeOpsBySession :many
SELECT * FROM node_ops WHERE session_id = ? ORDER BY created_at DESC;

-- name: ListAssistedNodeOps :many
-- The browser-recoverable assisted lifecycle surface - high-frequency
-- spawn/terminate truth stays attached to session/audit context.
SELECT * FROM node_ops WHERE kind IN ('bootstrap','upgrade','uninstall')
ORDER BY created_at DESC LIMIT 200;

-- name: ListOpenNodeOps :many
SELECT * FROM node_ops WHERE state IN ('queued','running') ORDER BY created_at;

-- name: ClaimNodeOp :execrows
-- Atomic conditional claim: the running transition must commit before
-- any remote side effect begins, making queued rows safely claimable
-- after a central restart.
UPDATE node_ops SET state = 'running', updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND state = 'queued';

-- name: CloseNodeOp :execrows
UPDATE node_ops SET state = ?, failure_class = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND state IN ('queued','running');

-- name: AdvanceNodeOpStage :exec
UPDATE node_ops SET stage = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: InterruptActiveAssistedOps :exec
-- Central boot sweep: a crash dropped the SSH transport and therefore
-- the operation's control evidence - active assisted operations become
-- interrupted/unknown, never reconstructed as success (section 15).
UPDATE node_ops SET state = 'interrupted', failure_class = 'central_restart',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE kind IN ('bootstrap','upgrade','uninstall') AND state IN ('queued','running');

-- name: UpdateNodeOpPayload :exec
UPDATE node_ops SET payload = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: CloseOpenNodeOpsForSession :exec
-- Force-forget closes every open operation on the row interrupted -
-- cancellation is not proof an already-delivered instruction failed.
UPDATE node_ops SET state = 'interrupted', failure_class = 'force_forget',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE session_id = ? AND state IN ('queued','running');

-- name: CloseOpenNodeOpsForNode :exec
-- Revocation closes still-open rows interrupted with revocation as the
-- failure class: effect unknown, never claimed either way.
UPDATE node_ops SET state = 'interrupted', failure_class = 'node_revoked',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE node_id = ? AND state IN ('queued','running');

-- name: InterruptRunningAssistedOps :exec
-- Central restart cannot keep an SSH stage executor alive: previously
-- running assisted rows become interrupted rather than pretending
-- continued execution. Spawn/terminate rows stay open for inventory
-- reconciliation.
UPDATE node_ops SET state = 'interrupted', failure_class = 'central_restart',
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE state = 'running' AND kind IN ('bootstrap','upgrade','uninstall');

-- name: DeleteTerminalNodeOpsForNode :exec
-- Node forget cleans dependent terminal rows inside its explicit
-- transaction - open rows gate the forget instead.
DELETE FROM node_ops WHERE node_id = ? AND state NOT IN ('queued','running');

-- name: CountOpenNodeOpsForNode :one
SELECT COUNT(1) FROM node_ops WHERE node_id = ? AND state IN ('queued','running');

-- name: UpdateSessionNodeTruth :exec
-- Durable per-session node truth: process-truth incorporation time,
-- owning generation identity, input reconciliation positions. Positions
-- and uncertainty metadata only - never input payload bytes.
UPDATE sessions SET process_truth_at = ?, generation_key = ?, generation_instance = ?,
    input_epoch = ?, input_highwater = ?, input_final_through = ?, input_evicted_through = ?
WHERE id = ?;

-- name: GetSessionNodeTruth :one
SELECT process_truth_at, generation_key, generation_instance,
       input_epoch, input_highwater, input_final_through, input_evicted_through
FROM sessions WHERE id = ?;

-- name: ListNodeTargetSessions :many
-- Non-terminal node-target rows for boot reconciliation - central never
-- marks them ended merely because transport state vanished.
SELECT id, name, target_id, state, generation_key, generation_instance,
       input_epoch, input_highwater, input_final_through, input_evicted_through,
       process_truth_at
FROM sessions WHERE target_kind = 'node' AND state NOT IN ('done','error','ended');

-- name: CountLiveNodeSessionsForNode :one
SELECT COUNT(1) FROM sessions
WHERE target_kind = 'node' AND target_id = ? AND state NOT IN ('done','error','ended');

-- name: UpdateSessionGenerationTruth :exec
-- Spawn-time projection: process-truth incorporation plus owning
-- generation identity only - the narrow-write discipline keeps input
-- epoch/highwater truth out of this write because zero-value params
-- would silently clobber the durable allocation.
UPDATE sessions SET process_truth_at = ?, generation_key = ?, generation_instance = ?
WHERE id = ?;

-- name: UpdateSessionInputEpoch :exec
-- Epoch allocation is durable before the resume/spawn frame carrying it
-- is dispatched - a central restart never reuses an epoch the node may
-- still hold evidence for. High-water resets with the epoch boundary.
UPDATE sessions SET input_epoch = ?, input_highwater = 0 WHERE id = ?;

-- name: UpdateSessionInputEvidence :exec
-- Node-reported input-final evidence positions only - never the epoch
-- allocation (central monotonic truth) and never the high-water
-- (central-send truth). Evidence durability gates the acknowledgment
-- that lets the node drop it.
UPDATE sessions SET input_final_through = ?, input_evicted_through = ?
WHERE id = ?;

-- name: UpdateSessionInputHighwater :exec
-- Per-frame send truth - positions are uncertainty metadata only, never
-- input payload bytes.
-- Max-semantics: ordering inversion between concurrent forwards must never
-- regress the durable position truth.
UPDATE sessions SET input_highwater = MAX(COALESCE(input_highwater, 0), sqlc.arg(input_highwater)) WHERE id = sqlc.arg(id);
