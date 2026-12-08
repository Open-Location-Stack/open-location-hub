-- +goose Up
ALTER TABLE public.hub_resource_ownership_claims
  ADD COLUMN geometry_source_revision_sha256 TEXT,
  ADD CONSTRAINT hub_owned_geometry_source_revision CHECK (
    geometry_source_revision_sha256 IS NULL OR
      (geometry_deleted IS FALSE AND geometry_source_revision_sha256 ~ '^[0-9a-f]{64}$')
  );

CREATE VIEW public.hub_geometry_source_evidence AS
SELECT workspace_id, resource_kind, resource_id, geometry_tombstone_foreign_id, geometry_source_revision_sha256
FROM public.hub_resource_ownership_claims
WHERE geometry_tombstone_foreign_id IS NOT NULL OR geometry_source_revision_sha256 IS NOT NULL;

REVOKE ALL ON public.hub_geometry_source_evidence FROM PUBLIC;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.record_hub_config_change() RETURNS TRIGGER
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
  xid XID8 := pg_current_xact_id();
  transaction_revision BIGINT;
  previous JSONB;
  current JSONB;
  owned_geometry JSONB;
  source_revision_sha256 TEXT;
BEGIN
  IF TG_OP <> 'INSERT' THEN
    previous := to_jsonb(OLD);
  END IF;
  IF TG_OP <> 'DELETE' THEN
    current := to_jsonb(NEW);
  END IF;
  IF TG_ARGV[0] IN ('zone', 'fence') AND COALESCE(current, previous)->>'workspace_id' IS NOT NULL THEN
    owned_geometry := COALESCE(current, previous);
    IF TG_OP <> 'DELETE' THEN
      source_revision_sha256 := NULLIF(current_setting('open_location_hub.geometry_source_revision_sha256', true), '');
    END IF;
  END IF;
  IF TG_OP = 'UPDATE' AND (previous - 'updated_at') = (current - 'updated_at')
    AND (owned_geometry IS NULL OR (previous->'payload')::text = (current->'payload')::text) THEN
    -- A protected receipt PUT can establish a fresh version for a missing
    -- receipt or a different source attestation, even if the payload is equal.
    IF owned_geometry IS NULL OR NOT EXISTS (
      SELECT 1 FROM public.hub_resource_ownership_claims
      WHERE resource_kind = TG_ARGV[0] AND resource_id = owned_geometry->>'id'
        AND workspace_id = owned_geometry->>'workspace_id'
        AND ((current_setting('open_location_hub.geometry_receipt_bootstrap', true) = 'true'
              AND geometry_revision IS NULL)
             OR (source_revision_sha256 IS NOT NULL
                 AND geometry_source_revision_sha256 IS DISTINCT FROM source_revision_sha256))
    ) THEN
      RETURN NULL;
    END IF;
  END IF;

  SELECT revision INTO transaction_revision
    FROM public.hub_config_outbox
    WHERE transaction_id = xid;
  IF NOT FOUND THEN
    UPDATE public.hub_config_head SET revision = revision + 1 WHERE singleton
      RETURNING revision INTO STRICT transaction_revision;
    INSERT INTO public.hub_config_outbox (revision, transaction_id)
      VALUES (transaction_revision, xid);
  END IF;

  INSERT INTO public.hub_config_changes (revision, resource_kind, operation, previous, current)
    VALUES (transaction_revision, TG_ARGV[0], TG_OP, previous, current);
  IF owned_geometry IS NOT NULL THEN
    UPDATE public.hub_resource_ownership_claims
      SET geometry_revision = transaction_revision,
          geometry_deleted = (TG_OP = 'DELETE'),
          geometry_payload_sha256 = encode(sha256(convert_to((current->'payload')::text, 'UTF8')), 'hex'),
          geometry_tombstone_foreign_id = CASE WHEN TG_OP = 'DELETE' THEN NULLIF(previous->>'foreign_id', '') END,
          geometry_source_revision_sha256 = source_revision_sha256
      WHERE resource_kind = TG_ARGV[0] AND resource_id = owned_geometry->>'id'
        AND workspace_id = owned_geometry->>'workspace_id';
    IF NOT FOUND THEN
      RAISE EXCEPTION 'owned geometry has no workspace claim' USING ERRCODE = '23514';
    END IF;
  END IF;
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.record_hub_config_change() RETURNS TRIGGER
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
  xid XID8 := pg_current_xact_id();
  transaction_revision BIGINT;
  previous JSONB;
  current JSONB;
  owned_geometry JSONB;
BEGIN
  IF TG_OP <> 'INSERT' THEN
    previous := to_jsonb(OLD);
  END IF;
  IF TG_OP <> 'DELETE' THEN
    current := to_jsonb(NEW);
  END IF;
  IF TG_ARGV[0] IN ('zone', 'fence') AND COALESCE(current, previous)->>'workspace_id' IS NOT NULL THEN
    owned_geometry := COALESCE(current, previous);
  END IF;
  IF TG_OP = 'UPDATE' AND (previous - 'updated_at') = (current - 'updated_at')
    AND (owned_geometry IS NULL OR (previous->'payload')::text = (current->'payload')::text) THEN
    -- A protected receipt PUT can establish a fresh configuration revision for
    -- existing geometry whose permanent claim predates receipt tracking.
    IF owned_geometry IS NULL
      OR current_setting('open_location_hub.geometry_receipt_bootstrap', true) IS DISTINCT FROM 'true'
      OR EXISTS (
        SELECT 1 FROM public.hub_resource_ownership_claims
        WHERE resource_kind = TG_ARGV[0] AND resource_id = owned_geometry->>'id'
          AND workspace_id = owned_geometry->>'workspace_id' AND geometry_revision IS NOT NULL
      ) THEN
      RETURN NULL;
    END IF;
  END IF;

  SELECT revision INTO transaction_revision
    FROM public.hub_config_outbox
    WHERE transaction_id = xid;
  IF NOT FOUND THEN
    UPDATE public.hub_config_head SET revision = revision + 1 WHERE singleton
      RETURNING revision INTO STRICT transaction_revision;
    INSERT INTO public.hub_config_outbox (revision, transaction_id)
      VALUES (transaction_revision, xid);
  END IF;

  INSERT INTO public.hub_config_changes (revision, resource_kind, operation, previous, current)
    VALUES (transaction_revision, TG_ARGV[0], TG_OP, previous, current);
  IF owned_geometry IS NOT NULL THEN
    UPDATE public.hub_resource_ownership_claims
      SET geometry_revision = transaction_revision,
          geometry_deleted = (TG_OP = 'DELETE'),
          geometry_payload_sha256 = encode(sha256(convert_to((current->'payload')::text, 'UTF8')), 'hex'),
          geometry_tombstone_foreign_id = CASE WHEN TG_OP = 'DELETE' THEN NULLIF(previous->>'foreign_id', '') END
      WHERE resource_kind = TG_ARGV[0] AND resource_id = owned_geometry->>'id'
        AND workspace_id = owned_geometry->>'workspace_id';
    IF NOT FOUND THEN
      RAISE EXCEPTION 'owned geometry has no workspace claim' USING ERRCODE = '23514';
    END IF;
  END IF;
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

DROP VIEW public.hub_geometry_source_evidence;
ALTER TABLE public.hub_resource_ownership_claims
  DROP CONSTRAINT hub_owned_geometry_source_revision,
  DROP COLUMN geometry_source_revision_sha256;
