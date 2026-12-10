-- name: GetWorkspaceTrackable :one
SELECT id, type, name, payload, created_at, updated_at, workspace_id
FROM trackables
WHERE id = sqlc.arg(id) AND workspace_id = sqlc.arg(workspace_id);

-- name: ListWorkspaceTrackables :many
SELECT id, type, name, payload, created_at, updated_at, workspace_id
FROM trackables
WHERE workspace_id = sqlc.arg(workspace_id)
ORDER BY created_at DESC;

-- name: UpdateWorkspaceTrackable :one
UPDATE trackables
SET type = sqlc.arg(type), name = sqlc.narg(name), payload = sqlc.arg(payload), updated_at = NOW()
WHERE id = sqlc.arg(id) AND workspace_id = sqlc.arg(workspace_id)
RETURNING id, type, name, payload, created_at, updated_at, workspace_id;

-- name: DeleteWorkspaceTrackable :one
DELETE FROM trackables
WHERE id = sqlc.arg(id) AND workspace_id = sqlc.arg(workspace_id)
RETURNING workspace_id;

-- name: ListWorkspaceMembershipFences :many
SELECT id, name, foreign_id, payload, created_at, updated_at, workspace_id, zone_ref
FROM fences
WHERE workspace_id = sqlc.arg(workspace_id) AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id;
