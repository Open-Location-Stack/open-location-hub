-- name: CreateZone :one
INSERT INTO zones (id, type, foreign_id, payload, workspace_id)
VALUES ($1, $2, $3, $4, sqlc.narg(workspace_id))
RETURNING id, type, foreign_id, payload, created_at, updated_at, workspace_id;

-- name: GetZone :one
SELECT id, type, foreign_id, payload, created_at, updated_at, workspace_id
FROM zones
WHERE id = $1;

-- name: ListZones :many
SELECT id, type, foreign_id, payload, created_at, updated_at, workspace_id
FROM zones
ORDER BY created_at DESC;

-- name: UpdateZone :one
UPDATE zones
SET type = $2,
    foreign_id = $3,
    payload = $4,
    updated_at = NOW()
WHERE id = $1
RETURNING id, type, foreign_id, payload, created_at, updated_at, workspace_id;

-- name: DeleteZone :one
DELETE FROM zones
WHERE id = $1
RETURNING workspace_id;

-- name: CreateProvider :one
INSERT INTO providers (id, type, name, payload, workspace_id)
VALUES ($1, $2, $3, $4, sqlc.narg(workspace_id))
RETURNING id, type, name, payload, created_at, updated_at, workspace_id;

-- name: GetProvider :one
SELECT id, type, name, payload, created_at, updated_at, workspace_id
FROM providers
WHERE id = $1;

-- name: GetWorkspaceProvider :one
SELECT id, type, name, payload, created_at, updated_at, workspace_id
FROM providers
WHERE id = $1 AND workspace_id = $1;

-- name: WorkspaceProviderExists :one
SELECT EXISTS (SELECT 1 FROM providers WHERE id = $1 AND workspace_id = $1);

-- name: ListProviders :many
SELECT id, type, name, payload, created_at, updated_at, workspace_id
FROM providers
ORDER BY created_at DESC;

-- name: UpdateProvider :one
UPDATE providers
SET type = $2,
    name = $3,
    payload = $4,
    updated_at = NOW()
WHERE id = $1
RETURNING id, type, name, payload, created_at, updated_at, workspace_id;

-- name: UpdateWorkspaceProvider :one
UPDATE providers
SET type = $2,
    name = $3,
    payload = $4,
    updated_at = NOW()
WHERE id = $1 AND workspace_id = $1
RETURNING id, type, name, payload, created_at, updated_at, workspace_id;

-- name: DeleteProvider :one
DELETE FROM providers
WHERE id = $1
RETURNING workspace_id;

-- name: DeleteWorkspaceProvider :one
DELETE FROM providers
WHERE id = $1 AND workspace_id = $1
RETURNING workspace_id;

-- name: CreateTrackable :one
INSERT INTO trackables (id, type, name, payload, workspace_id)
VALUES ($1, $2, $3, $4, sqlc.narg(workspace_id))
RETURNING id, type, name, payload, created_at, updated_at, workspace_id;

-- name: GetTrackable :one
SELECT id, type, name, payload, created_at, updated_at, workspace_id
FROM trackables
WHERE id = $1;

-- name: ListTrackables :many
SELECT id, type, name, payload, created_at, updated_at, workspace_id
FROM trackables
ORDER BY created_at DESC;

-- name: UpdateTrackable :one
UPDATE trackables
SET type = $2,
    name = $3,
    payload = $4,
    updated_at = NOW()
WHERE id = $1
RETURNING id, type, name, payload, created_at, updated_at, workspace_id;

-- name: DeleteTrackable :one
DELETE FROM trackables
WHERE id = $1
RETURNING workspace_id;

-- name: CreateFence :one
INSERT INTO fences (id, name, foreign_id, payload, workspace_id)
VALUES ($1, $2, $3, $4, sqlc.narg(workspace_id))
RETURNING id, name, foreign_id, payload, created_at, updated_at, workspace_id, zone_ref;

-- name: GetFence :one
SELECT id, name, foreign_id, payload, created_at, updated_at, workspace_id, zone_ref
FROM fences
WHERE id = $1;

-- name: ListFences :many
SELECT id, name, foreign_id, payload, created_at, updated_at, workspace_id, zone_ref
FROM fences
ORDER BY created_at DESC;

-- name: UpdateFence :one
UPDATE fences
SET name = $2,
    foreign_id = $3,
    payload = $4,
    updated_at = NOW()
WHERE id = $1
RETURNING id, name, foreign_id, payload, created_at, updated_at, workspace_id, zone_ref;

-- name: DeleteFence :one
DELETE FROM fences
WHERE id = $1
RETURNING workspace_id;
