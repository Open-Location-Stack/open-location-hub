-- +goose Up
DROP INDEX zones_foreign_id_unique;

CREATE UNIQUE INDEX zones_owned_foreign_id_unique ON zones (workspace_id, foreign_id)
WHERE workspace_id IS NOT NULL AND foreign_id IS NOT NULL AND foreign_id <> '';

CREATE UNIQUE INDEX zones_legacy_foreign_id_unique ON zones (foreign_id)
WHERE workspace_id IS NULL AND foreign_id IS NOT NULL AND foreign_id <> '';

-- +goose Down
-- Recreating the global constraint requires resolving any shared aliases first.
CREATE UNIQUE INDEX zones_foreign_id_unique ON zones (foreign_id)
WHERE foreign_id IS NOT NULL AND foreign_id <> '';

DROP INDEX zones_owned_foreign_id_unique;
DROP INDEX zones_legacy_foreign_id_unique;
