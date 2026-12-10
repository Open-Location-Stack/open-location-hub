-- +goose Up
ALTER TABLE public.hub_resource_ownership_claims
  ADD COLUMN geometry_revision BIGINT,
  ADD COLUMN geometry_deleted BOOLEAN,
  ADD COLUMN geometry_payload_sha256 TEXT,
  ADD CONSTRAINT hub_owned_geometry_receipt CHECK (
    (geometry_revision IS NULL AND geometry_deleted IS NULL AND geometry_payload_sha256 IS NULL)
    OR (
      resource_kind IN ('zone', 'fence') AND geometry_revision IS NOT NULL AND geometry_revision > 0
      AND geometry_deleted IS NOT NULL
      AND (
        (geometry_deleted AND geometry_payload_sha256 IS NULL)
        OR (NOT geometry_deleted AND geometry_payload_sha256 IS NOT NULL
            AND geometry_payload_sha256 ~ '^[0-9a-f]{64}$')
      )
    )
  );

CREATE VIEW public.hub_geometry_commit_receipts AS
SELECT workspace_id, resource_kind, resource_id, geometry_revision, geometry_deleted, geometry_payload_sha256
FROM public.hub_resource_ownership_claims
WHERE resource_kind IN ('zone', 'fence');

REVOKE ALL ON public.hub_geometry_commit_receipts FROM PUBLIC;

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
  -- JSONB equality ignores some lexical differences in numbers. Commit a new
  -- owned geometry revision if its persisted digest would change.
  IF TG_OP = 'UPDATE' AND (previous - 'updated_at') = (current - 'updated_at')
    AND (owned_geometry IS NULL OR (previous->'payload')::text = (current->'payload')::text) THEN
    RETURN NULL;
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
          geometry_payload_sha256 = encode(sha256(convert_to((current->'payload')::text, 'UTF8')), 'hex')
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
BEGIN
  IF TG_OP <> 'INSERT' THEN
    previous := to_jsonb(OLD);
  END IF;
  IF TG_OP <> 'DELETE' THEN
    current := to_jsonb(NEW);
  END IF;
  IF TG_OP = 'UPDATE' AND (previous - 'updated_at') = (current - 'updated_at') THEN
    RETURN NULL;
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
  RETURN NULL;
END;
$$;
-- +goose StatementEnd

DROP VIEW public.hub_geometry_commit_receipts;
ALTER TABLE public.hub_resource_ownership_claims
  DROP CONSTRAINT hub_owned_geometry_receipt,
  DROP COLUMN geometry_revision,
  DROP COLUMN geometry_deleted,
  DROP COLUMN geometry_payload_sha256;
