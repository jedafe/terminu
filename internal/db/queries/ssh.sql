-- name: CreateSSHProfile :one
INSERT INTO ssh_profiles (name, host, port, user, auth_kind, secret_ref, shell)
VALUES (?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: GetSSHProfile :one
SELECT * FROM ssh_profiles WHERE id = ?;

-- name: ListSSHProfiles :many
SELECT * FROM ssh_profiles ORDER BY name;

-- name: UpdateSSHProfile :exec
UPDATE ssh_profiles SET name = ?, host = ?, port = ?, user = ?, auth_kind = ?,
    secret_ref = ?, shell = ?,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
WHERE id = ?;

-- name: DeleteSSHProfile :exec
DELETE FROM ssh_profiles WHERE id = ?;

-- name: CountSSHProfilesBySecretRef :one
SELECT COUNT(1) FROM ssh_profiles WHERE secret_ref = ?;

-- name: ListSSHProfilesBySecretRef :many
SELECT id, name FROM ssh_profiles WHERE secret_ref = ? ORDER BY name;
