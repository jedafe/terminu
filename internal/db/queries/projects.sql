-- Ref: .teos/sections/16-project-os.md

-- name: CreateProject :one
INSERT INTO projects (
    id, name, purpose, stage, repo_state, rigor, corpus_dir, instance,
    root_path, root_key, stack_json, agents_json, surfaces_json, bridges_json,
    evidence_json, open_questions_json, created_by
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetProject :one
SELECT * FROM projects WHERE id = ?;

-- name: ProjectRootExists :one
SELECT id FROM projects WHERE root_key = ?;

-- name: ListProjects :many
SELECT * FROM projects ORDER BY updated_at DESC, name;

-- name: UpdateProjectMetadata :one
UPDATE projects SET
    name = ?, purpose = ?, stage = ?, repo_state = ?, rigor = ?,
    stack_json = ?, agents_json = ?, surfaces_json = ?, bridges_json = ?,
    evidence_json = ?, open_questions_json = ?,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?
RETURNING *;

-- name: DeleteProject :exec
DELETE FROM projects WHERE id = ?;

-- name: CountProjectSessions :one
SELECT COUNT(*) FROM sessions WHERE project_id = ?;

-- Needs-you follows the shell rule documented in sections/16: low-confidence
-- waits never count. The latest state-log row for a session currently waiting
-- is the detection write that opened the episode, so its confidence is the
-- episode confidence; absent log truth counts, matching the shell.
-- name: CountProjectNeedsYou :one
SELECT COUNT(*) FROM sessions s
WHERE s.project_id = ? AND s.state = 'waiting-for-input'
AND COALESCE((
    SELECT l.confidence FROM session_state_log l
    WHERE l.session_id = s.id
    ORDER BY l.id DESC LIMIT 1
), 'high') != 'low';

-- name: CountProjectActiveScopes :one
SELECT COUNT(*) FROM project_scopes WHERE project_id = ? AND status = 'active';

-- name: ListSessionsByProject :many
SELECT * FROM sessions WHERE project_id = ? ORDER BY created_at DESC;

-- name: ListWorkspacesByProject :many
SELECT id, name, layout, last_open_session, updated_at, project_id
FROM workspaces WHERE project_id = ? ORDER BY name;

-- name: GetWorkspaceByProject :one
SELECT id, name, layout, last_open_session, updated_at, project_id
FROM workspaces WHERE project_id = ? ORDER BY updated_at DESC LIMIT 1;

-- name: CreateWorkspaceForProject :one
INSERT INTO workspaces (name, layout, project_id)
VALUES (?, ?, ?)
RETURNING id, name, layout, last_open_session, updated_at, project_id;

-- name: ListProfilesByProject :many
SELECT * FROM launch_profiles WHERE project_id = ? ORDER BY tool, name;

-- name: GetProfileByProjectTool :one
SELECT * FROM launch_profiles
WHERE project_id = ? AND tool = ?
ORDER BY updated_at DESC LIMIT 1;

-- name: UpdateSessionProject :exec
UPDATE sessions SET project_id = ? WHERE id = ?;

-- name: CreateProjectScope :one
INSERT INTO project_scopes (
    id, project_id, session_id, task_ref, scope_text, paths_json,
    status, declared_by, completed_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetProjectScope :one
SELECT * FROM project_scopes WHERE id = ? AND project_id = ?;

-- name: ListProjectScopes :many
SELECT * FROM project_scopes
WHERE project_id = ?
ORDER BY CASE status WHEN 'active' THEN 0 WHEN 'completed' THEN 1 ELSE 2 END,
    updated_at DESC;

-- name: ListActiveProjectScopes :many
SELECT * FROM project_scopes
WHERE project_id = ? AND status = 'active'
ORDER BY updated_at DESC;

-- name: UpdateProjectScope :one
UPDATE project_scopes SET
    task_ref = ?, scope_text = ?, paths_json = ?, status = ?,
    completed_at = ?, updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ? AND project_id = ?
RETURNING *;

-- name: DeleteProjectScope :execrows
DELETE FROM project_scopes WHERE id = ? AND project_id = ?;

-- name: CreateProjectHealthRun :one
INSERT INTO project_health_runs (
    id, project_id, trigger_kind, state, file_count, byte_count, capped,
    findings_json, repair_prompt, error, started_at, finished_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetLatestProjectHealthRun :one
SELECT * FROM project_health_runs
WHERE project_id = ?
ORDER BY started_at DESC, rowid DESC LIMIT 1;

-- name: ListProjectHealthRunIDs :many
SELECT id FROM project_health_runs
WHERE project_id = ?
ORDER BY started_at DESC, rowid DESC;

-- name: DeleteProjectHealthRun :execrows
DELETE FROM project_health_runs WHERE id = ? AND project_id = ?;
