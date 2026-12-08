-- name: GetWorkspaceGeometryCommitReceipts :many
SELECT receipt.resource_kind, receipt.resource_id, receipt.geometry_revision,
  receipt.geometry_deleted, receipt.geometry_payload_sha256, tombstone.geometry_tombstone_foreign_id
FROM hub_geometry_commit_receipts AS receipt
LEFT JOIN hub_geometry_tombstone_sources AS tombstone USING (workspace_id, resource_kind, resource_id)
WHERE receipt.workspace_id = sqlc.arg(workspace_id)
  AND ((receipt.resource_kind = 'zone' AND receipt.resource_id = ANY(sqlc.arg(zone_ids)::text[]))
    OR (receipt.resource_kind = 'fence' AND receipt.resource_id = ANY(sqlc.arg(fence_ids)::text[])))
ORDER BY receipt.resource_kind, receipt.resource_id;

-- name: EnableGeometryReceiptBootstrap :exec
SELECT set_config('open_location_hub.geometry_receipt_bootstrap', 'true', true);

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
