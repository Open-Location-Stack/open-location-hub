-- name: GetWorkspaceGeometryCommitReceipts :many
SELECT resource_kind, resource_id, geometry_revision, geometry_deleted, geometry_payload_sha256
FROM hub_geometry_commit_receipts
WHERE workspace_id = sqlc.arg(workspace_id)
  AND ((resource_kind = 'zone' AND resource_id = ANY(sqlc.arg(zone_ids)::text[]))
    OR (resource_kind = 'fence' AND resource_id = ANY(sqlc.arg(fence_ids)::text[])))
ORDER BY resource_kind, resource_id;

-- name: GetWorkspaceGeometryWriteReceipt :one
SELECT geometry_revision, geometry_payload_sha256
FROM hub_geometry_commit_receipts
WHERE workspace_id = sqlc.arg(workspace_id)
  AND resource_kind = sqlc.arg(resource_kind)
  AND resource_id = sqlc.arg(resource_id)
  AND geometry_revision > 0
  AND geometry_deleted = sqlc.arg(deleted)::boolean
  AND (geometry_deleted OR geometry_payload_sha256 =
       encode(sha256(convert_to((sqlc.narg(payload)::jsonb)::text, 'UTF8')), 'hex'));
