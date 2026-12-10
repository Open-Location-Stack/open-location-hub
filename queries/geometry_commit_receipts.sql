-- name: GetWorkspaceGeometryCommitReceipts :many
SELECT receipt.resource_kind, receipt.resource_id, receipt.geometry_revision,
  receipt.geometry_deleted, receipt.geometry_payload_sha256,
  evidence.geometry_tombstone_foreign_id, evidence.geometry_source_revision_sha256
FROM hub_geometry_commit_receipts AS receipt
LEFT JOIN hub_geometry_source_evidence AS evidence USING (workspace_id, resource_kind, resource_id)
WHERE receipt.workspace_id = sqlc.arg(workspace_id)
  AND ((receipt.resource_kind = 'zone' AND receipt.resource_id = ANY(sqlc.arg(zone_ids)::text[]))
    OR (receipt.resource_kind = 'fence' AND receipt.resource_id = ANY(sqlc.arg(fence_ids)::text[])))
ORDER BY receipt.resource_kind, receipt.resource_id;

-- name: EnableGeometryReceiptBootstrap :exec
SELECT set_config('open_location_hub.geometry_receipt_bootstrap', 'true', true);

-- name: SetGeometrySourceRevision :exec
SELECT set_config('open_location_hub.geometry_source_revision_sha256', sqlc.arg(source_revision_sha256)::text, true);

-- name: GetWorkspaceGeometryWriteReceipt :one
SELECT receipt.geometry_revision, receipt.geometry_payload_sha256
FROM hub_geometry_commit_receipts AS receipt
LEFT JOIN hub_geometry_source_evidence AS evidence USING (workspace_id, resource_kind, resource_id)
WHERE receipt.workspace_id = sqlc.arg(workspace_id)
  AND receipt.resource_kind = sqlc.arg(resource_kind)
  AND receipt.resource_id = sqlc.arg(resource_id)
  AND receipt.geometry_revision > 0
  AND receipt.geometry_deleted = sqlc.arg(deleted)::boolean
  AND (sqlc.narg(expected_source_revision)::text IS NULL
       OR evidence.geometry_source_revision_sha256 = sqlc.narg(expected_source_revision))
  AND (receipt.geometry_deleted OR receipt.geometry_payload_sha256 =
       encode(sha256(convert_to((sqlc.narg(payload)::jsonb)::text, 'UTF8')), 'hex'));
