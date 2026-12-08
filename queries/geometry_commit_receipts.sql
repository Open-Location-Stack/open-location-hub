-- name: GetWorkspaceGeometryCommitReceipts :many
SELECT resource_kind, resource_id, geometry_revision, geometry_deleted, geometry_payload_sha256
FROM hub_geometry_commit_receipts
WHERE workspace_id = sqlc.arg(workspace_id)
  AND ((resource_kind = 'zone' AND resource_id = ANY(sqlc.arg(zone_ids)::text[]))
    OR (resource_kind = 'fence' AND resource_id = ANY(sqlc.arg(fence_ids)::text[])))
ORDER BY resource_kind, resource_id;
