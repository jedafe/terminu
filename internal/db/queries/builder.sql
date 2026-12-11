-- Ref: .teos/sections/14-prompt-builder.md - schema is data, not code.

-- name: CreateBuilderField :one
INSERT INTO builder_fields (pack, "key", label, type, help, options_json,
    fragment, default_json, sort, enabled, origin, seed_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version;

-- name: GetBuilderField :one
SELECT id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_fields WHERE id = ?;

-- name: GetBuilderFieldByKey :one
SELECT id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_fields WHERE pack = ? AND "key" = ?;

-- name: ListBuilderFields :many
SELECT id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_fields ORDER BY pack, sort, "key";

-- name: ListBuilderFieldsByPack :many
SELECT id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_fields WHERE pack = ? ORDER BY sort, "key";

-- name: ListEnabledBuilderFields :many
SELECT id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_fields WHERE enabled = 1 ORDER BY pack, sort, "key";

-- name: UpdateBuilderField :one
-- Admin mutation freezes seed rows against later seed overwrite.
UPDATE builder_fields SET label = ?, type = ?, help = ?, options_json = ?,
    fragment = ?, default_json = ?, sort = ?, enabled = ?,
    customized_at = CASE WHEN origin = 'seed'
        THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE customized_at END,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    version = version + 1
WHERE id = ? AND version = ?
RETURNING id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version;

-- name: DeleteBuilderField :one
DELETE FROM builder_fields WHERE id = ? AND version = ?
RETURNING id, pack, "key", label, type, help, options_json, fragment, default_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version;

-- name: DisableRetiredUncustomizedSeedBuilderField :exec
-- Seed sync disables rows the current seed document no longer carries. The
-- enabled guard makes retirement of an already-disabled row a true no-op.
UPDATE builder_fields SET enabled = 0,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    version = version + 1
WHERE id = ? AND origin = 'seed' AND customized_at IS NULL AND enabled != 0;

-- name: UpsertSeedBuilderField :exec
-- Boot seed-sync may refresh only uncustomized seed rows. Custom rows and
-- admin-frozen seed rows keep their contents and enabled state. The null-safe
-- change comparison keeps an unchanged seed document from churning the row's
-- optimistic-concurrency version or updated_at timestamp.
INSERT INTO builder_fields (pack, "key", label, type, help, options_json,
    fragment, default_json, sort, enabled, origin, seed_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'seed', ?)
ON CONFLICT(pack, "key") DO UPDATE SET
    label = excluded.label,
    type = excluded.type,
    help = excluded.help,
    options_json = excluded.options_json,
    fragment = excluded.fragment,
    default_json = excluded.default_json,
    sort = excluded.sort,
    enabled = excluded.enabled,
    seed_version = excluded.seed_version,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    version = builder_fields.version + 1
WHERE builder_fields.origin = 'seed' AND builder_fields.customized_at IS NULL AND (
    builder_fields.label IS NOT excluded.label OR
    builder_fields.type IS NOT excluded.type OR
    builder_fields.help IS NOT excluded.help OR
    builder_fields.options_json IS NOT excluded.options_json OR
    builder_fields.fragment IS NOT excluded.fragment OR
    builder_fields.default_json IS NOT excluded.default_json OR
    builder_fields.sort IS NOT excluded.sort OR
    builder_fields.enabled IS NOT excluded.enabled OR
    builder_fields.seed_version IS NOT excluded.seed_version
);

-- name: CreateBuilderTemplate :one
INSERT INTO builder_templates (pack, "key", name, description, skeleton,
    values_json, sort, enabled, origin, seed_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version;

-- name: GetBuilderTemplate :one
SELECT id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_templates WHERE id = ?;

-- name: GetBuilderTemplateByKey :one
SELECT id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_templates WHERE pack = ? AND "key" = ?;

-- name: ListBuilderTemplates :many
SELECT id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_templates ORDER BY pack, sort, "key";

-- name: ListBuilderTemplatesByPack :many
SELECT id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_templates WHERE pack = ? ORDER BY sort, "key";

-- name: ListEnabledBuilderTemplates :many
SELECT id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version FROM builder_templates WHERE enabled = 1 ORDER BY pack, sort, "key";

-- name: UpdateBuilderTemplate :one
-- Admin mutation freezes seed rows against later seed overwrite.
UPDATE builder_templates SET name = ?, description = ?, skeleton = ?,
    values_json = ?, sort = ?, enabled = ?,
    customized_at = CASE WHEN origin = 'seed'
        THEN strftime('%Y-%m-%dT%H:%M:%fZ','now') ELSE customized_at END,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    version = version + 1
WHERE id = ? AND version = ?
RETURNING id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version;

-- name: DeleteBuilderTemplate :one
DELETE FROM builder_templates WHERE id = ? AND version = ?
RETURNING id, pack, "key", name, description, skeleton, values_json, sort, enabled, origin, seed_version, customized_at, created_at, updated_at, version;

-- name: DisableRetiredUncustomizedSeedBuilderTemplate :exec
UPDATE builder_templates SET enabled = 0,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    version = version + 1
WHERE id = ? AND origin = 'seed' AND customized_at IS NULL AND enabled != 0;

-- name: UpsertSeedBuilderTemplate :exec
-- The null-safe change comparison keeps an unchanged seed document from
-- churning the row's optimistic-concurrency version or updated_at timestamp.
INSERT INTO builder_templates (pack, "key", name, description, skeleton,
    values_json, sort, enabled, origin, seed_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'seed', ?)
ON CONFLICT(pack, "key") DO UPDATE SET
    name = excluded.name,
    description = excluded.description,
    skeleton = excluded.skeleton,
    values_json = excluded.values_json,
    sort = excluded.sort,
    enabled = excluded.enabled,
    seed_version = excluded.seed_version,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ','now'),
    version = builder_templates.version + 1
WHERE builder_templates.origin = 'seed' AND builder_templates.customized_at IS NULL AND (
    builder_templates.name IS NOT excluded.name OR
    builder_templates.description IS NOT excluded.description OR
    builder_templates.skeleton IS NOT excluded.skeleton OR
    builder_templates.values_json IS NOT excluded.values_json OR
    builder_templates.sort IS NOT excluded.sort OR
    builder_templates.enabled IS NOT excluded.enabled OR
    builder_templates.seed_version IS NOT excluded.seed_version
);
