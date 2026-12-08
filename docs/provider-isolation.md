# Formation provider isolation audit

FORMATION's shared Hub design uses the workspace ID as its initial OMLOX
provider ID. Each asset retains its own trackable ID. A workspace must be able
to use its assigned provider without reading or changing another workspace's
metadata, locations, or derived events.

Run `just bootstrap`, `just generate`, and `just test-provider-isolation` with
Docker available. The suite uses two signed Dex identities and isolated Hub
dependencies. The development permission fixture maps those identities to
their corresponding resource paths. A fixture property identifies the intended
workspace on pre-provisioned resources. The current Hub does not enforce that
property as resource ownership. The two workspaces' fences intentionally cover
the same coordinates.

## Baseline at Hub `bb206b2`

The December 8, 2026 run on the ported harness at `41ee683` produced 8 passing
and 17 failing top-level scenarios. All nine endpoint checks inside the
collection scenario failed.

| Area | Passed | Failed | Remaining gaps |
| --- | ---: | ---: | --- |
| REST | 6 | 9 | Provider creation, bulk ingest and deletion, mixed batches, zone and trackable references, provider assignments, collections |
| WebSocket and metadata | 1 | 6 | Foreign filters and publications, unfiltered location, motion and fence delivery, metadata notifications |
| Spatial evaluation | 0 | 1 | Foreign fence evaluated for an observation in an overlapping area |
| Shared provider tracks | 1 | 1 | Forced reprocessing preserves both explicitly addressed tracks. Omitting trackables still associates an observation with both assets |

The audit exercises REST, WebSocket and in-process spatial behavior. Run
additional cases against Kafka processors and checkpoints before allowing
multiple workspaces on the same Hub.

## Required for shared hosting

- Resolve workspace and provider grants from the verified caller and a
  server-managed binding. Store authoritative ownership for providers,
  trackables, zones and fences. OMLOX zone and floor IDs describe coordinates
  and carry no authority on their own.
- Scope reads and references before access. Check every item before admitting
  a batch or publishing its first event. Require an explicit asset identity
  for FORMATION's shared-provider feed.
- Apply the same boundary in metadata synchronization, live subscriptions,
  derived-event delivery, and spatial evaluation. Verify that overlapping
  positions and identical partner source IDs stay isolated after restart and
  replay. Test MQTT and RPC before enabling them for scoped callers.

The dedicated Alder Pump Works pilot uses a single workspace. The shared Hub
gate remains open until the isolation scenarios pass.
