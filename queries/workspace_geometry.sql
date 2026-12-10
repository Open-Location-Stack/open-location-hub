-- name: GetWorkspaceZone :one
SELECT * FROM zones
WHERE workspace_id = sqlc.arg(workspace_id) AND id = sqlc.arg(id);

-- name: ListWorkspaceZones :many
SELECT * FROM zones
WHERE workspace_id = sqlc.arg(workspace_id)
ORDER BY created_at DESC;

-- name: UpdateWorkspaceZone :one
UPDATE zones
SET type = sqlc.arg(type),
    foreign_id = sqlc.narg(foreign_id),
    payload = sqlc.arg(payload),
    updated_at = NOW()
WHERE workspace_id = sqlc.arg(workspace_id) AND id = sqlc.arg(id)
  AND (sqlc.narg(expected_foreign_id)::text IS NULL OR foreign_id = sqlc.narg(expected_foreign_id))
RETURNING *;

-- name: DeleteWorkspaceZone :one
DELETE FROM zones
WHERE workspace_id = sqlc.arg(workspace_id) AND id = sqlc.arg(id)
  AND (sqlc.narg(expected_foreign_id)::text IS NULL OR foreign_id = sqlc.narg(expected_foreign_id))
RETURNING workspace_id;

-- name: ResolveWorkspaceZoneID :one
SELECT id FROM zones
WHERE workspace_id = sqlc.arg(workspace_id)
  AND (id = sqlc.narg(zone_id) OR (foreign_id <> '' AND foreign_id = sqlc.arg(reference)))
ORDER BY (id = sqlc.narg(zone_id)) DESC NULLS LAST
LIMIT 1;

-- name: ResolveUnscopedZoneID :one
SELECT id FROM zones
WHERE id = sqlc.narg(zone_id)
   OR (workspace_id IS NULL AND foreign_id <> '' AND foreign_id = sqlc.arg(reference))
ORDER BY (id = sqlc.narg(zone_id)) DESC NULLS LAST
LIMIT 1;

-- name: GetWorkspaceFence :one
SELECT * FROM fences
WHERE workspace_id = sqlc.arg(workspace_id) AND id = sqlc.arg(id);

-- name: GetFenceWorkspace :one
SELECT workspace_id FROM fences WHERE id = $1;

-- name: ListWorkspaceFences :many
SELECT * FROM fences
WHERE workspace_id = sqlc.arg(workspace_id)
ORDER BY created_at DESC;

-- name: UpdateFenceWithOwner :one
UPDATE fences
SET name = sqlc.narg(name),
    foreign_id = sqlc.narg(foreign_id),
    payload = sqlc.arg(payload),
    updated_at = NOW()
WHERE workspace_id IS NOT DISTINCT FROM sqlc.narg(workspace_id) AND id = sqlc.arg(id)
  AND (sqlc.narg(expected_foreign_id)::text IS NULL OR foreign_id = sqlc.narg(expected_foreign_id))
RETURNING *;

-- name: DeleteWorkspaceFence :one
DELETE FROM fences
WHERE workspace_id = sqlc.arg(workspace_id) AND id = sqlc.arg(id)
  AND (sqlc.narg(expected_foreign_id)::text IS NULL OR foreign_id = sqlc.narg(expected_foreign_id))
RETURNING workspace_id;
