-- +goose Up
-- Existing metadata remains unowned until a trusted writer binds it explicitly.
ALTER TABLE providers
  ADD COLUMN workspace_id TEXT,
  ADD CONSTRAINT providers_workspace_identity
    CHECK (workspace_id IS NULL OR (workspace_id <> '' AND workspace_id = id)),
  ADD CONSTRAINT providers_unique_workspace UNIQUE (workspace_id);

ALTER TABLE trackables
  ADD COLUMN workspace_id TEXT REFERENCES providers (workspace_id),
  ADD CONSTRAINT trackables_owned_provider
    CHECK (workspace_id IS NULL OR
      COALESCE(payload -> 'location_providers', '[]'::jsonb) IN ('[]'::jsonb, jsonb_build_array(workspace_id)));

ALTER TABLE zones
  ADD COLUMN workspace_id TEXT REFERENCES providers (workspace_id),
  ADD CONSTRAINT zones_workspace_identity UNIQUE (workspace_id, id);

ALTER TABLE fences ADD COLUMN workspace_id TEXT REFERENCES providers (workspace_id);
ALTER TABLE fences
  ADD COLUMN zone_ref UUID GENERATED ALWAYS AS (
    CASE WHEN workspace_id IS NOT NULL THEN (payload ->> 'zone_id')::uuid END
  ) STORED,
  ADD CONSTRAINT fences_owned_local_zone
    CHECK (workspace_id IS NULL OR COALESCE(payload ->> 'crs', 'EPSG:4326') <> 'local' OR zone_ref IS NOT NULL),
  ADD CONSTRAINT fences_owned_zone FOREIGN KEY (workspace_id, zone_ref) REFERENCES zones (workspace_id, id);

CREATE INDEX trackables_workspace_id ON trackables (workspace_id);
CREATE INDEX fences_workspace_zone ON fences (workspace_id, zone_ref);

-- Claims are permanent, including after deletion of the resource or provider.
-- The trigger takes each identity from the typed row (TEXT or canonical UUID).
CREATE TABLE public.hub_resource_ownership_claims (
  resource_kind TEXT NOT NULL CHECK (resource_kind IN ('location_provider', 'trackable', 'zone', 'fence')),
  resource_id TEXT NOT NULL,
  workspace_id TEXT NOT NULL CHECK (workspace_id <> ''),
  PRIMARY KEY (resource_kind, resource_id)
);

REVOKE ALL ON TABLE public.hub_resource_ownership_claims FROM PUBLIC;

-- +goose StatementBegin
CREATE FUNCTION public.guard_hub_resource_ownership() RETURNS TRIGGER
LANGUAGE plpgsql SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  claimed_workspace TEXT;
BEGIN
  IF TG_OP = 'UPDATE' THEN
    IF OLD.workspace_id IS NOT NULL AND
      (NEW.id IS DISTINCT FROM OLD.id OR NEW.workspace_id IS DISTINCT FROM OLD.workspace_id) THEN
      RAISE EXCEPTION 'a claimed Hub resource cannot change identity or workspace' USING ERRCODE = '23514';
    END IF;
    IF NEW.id IS NOT DISTINCT FROM OLD.id AND NEW.workspace_id IS NOT DISTINCT FROM OLD.workspace_id THEN
      RETURN NEW;
    END IF;
  END IF;

  -- The existing BEFORE STATEMENT configuration trigger serializes metadata
  -- writes before this row trigger runs.
  IF NEW.workspace_id IS NOT NULL THEN
    INSERT INTO public.hub_resource_ownership_claims (resource_kind, resource_id, workspace_id)
      VALUES (TG_ARGV[0], NEW.id::text, NEW.workspace_id)
      ON CONFLICT (resource_kind, resource_id) DO NOTHING;
  END IF;
  SELECT workspace_id INTO claimed_workspace FROM public.hub_resource_ownership_claims
    WHERE resource_kind = TG_ARGV[0] AND resource_id = NEW.id::text;
  IF FOUND AND claimed_workspace IS DISTINCT FROM NEW.workspace_id THEN
    RAISE EXCEPTION 'a claimed Hub resource cannot be reused by another workspace or without an owner'
      USING ERRCODE = '23514';
  END IF;
  RETURN NEW;
END;
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION public.guard_hub_resource_ownership() FROM PUBLIC;

CREATE TRIGGER hub_ownership_providers BEFORE INSERT OR UPDATE ON providers
  FOR EACH ROW EXECUTE FUNCTION public.guard_hub_resource_ownership('location_provider');
CREATE TRIGGER hub_ownership_trackables BEFORE INSERT OR UPDATE ON trackables
  FOR EACH ROW EXECUTE FUNCTION public.guard_hub_resource_ownership('trackable');
CREATE TRIGGER hub_ownership_zones BEFORE INSERT OR UPDATE ON zones
  FOR EACH ROW EXECUTE FUNCTION public.guard_hub_resource_ownership('zone');
CREATE TRIGGER hub_ownership_fences BEFORE INSERT OR UPDATE ON fences
  FOR EACH ROW EXECUTE FUNCTION public.guard_hub_resource_ownership('fence');

-- +goose Down
DROP TRIGGER hub_ownership_fences ON fences;
DROP TRIGGER hub_ownership_zones ON zones;
DROP TRIGGER hub_ownership_trackables ON trackables;
DROP TRIGGER hub_ownership_providers ON providers;
DROP FUNCTION public.guard_hub_resource_ownership();
DROP TABLE public.hub_resource_ownership_claims;

ALTER TABLE fences DROP COLUMN zone_ref, DROP COLUMN workspace_id;
ALTER TABLE trackables DROP COLUMN workspace_id;
ALTER TABLE zones DROP COLUMN workspace_id;
ALTER TABLE providers DROP COLUMN workspace_id;
