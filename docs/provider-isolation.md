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

## Explicit addressing and Kafka replay

With explicit addressing configured for workspace A, the Dex audit passes
10 of 25 top-level scenarios. It now rejects an omitted trackable ID and an
asset that is not assigned to the provider. The latter is a provider assignment
check. Changes to assignment and other cross-workspace authorization still
need their own checks. All nine collection endpoint checks remain open.

`TestKafkaSharedProviderTracksSurviveRestartAndRefresh` uses a real broker and
the production Go gateway, router and estimator. It exercises whole-batch
rejection, progress past an implicitly associated retained observation,
projection restore, force refresh and independent post-restart movement.

## Trusted observation publication

When `AUTH_SCOPE_BINDINGS_FILE` is configured, a workspace-bound caller's REST
or WebSocket location and proximity batch must use exactly its bound provider
ID on every observation. The Hub rejects out-of-scope batches before metadata
lookup, event publication, or Kafka append. Each workspace-bound location
explicitly names one trackable the workspace owns and has assigned to that
provider. A workspace-bound proximity request fails because the payload has
no trackable ID. Local-coordinate, RFID and iBeacon locations resolve their
source zone within the workspace before the batch is accepted. Global sources
may remain opaque for other location technologies. The live-location queue
preserves the caller's workspace, so direct geofence evaluation and its
logical membership updates use the owned fences. Live subscription delivery
has a separate shared-hosting requirement.

## Provider REST ownership

`TestWorkspaceProviderREST` exercises the signed workspace and operator
bindings with the production REST router and PostgreSQL. It covers provider
creation, metadata and sensors, collections, and single and bulk reads and
deletes of current locations. A tenant's provider must have a matching
authoritative owner, even when its role has broad route permissions. Tenant
access to an existing unowned provider starts after explicit operator adoption.

Provider-to-trackable and logical provider-to-fence reads apply ownership on
both the requested provider and returned metadata. Geometric queries also
depend on the scope of the projection and fence catalog used for evaluation.

## Zone and fence metadata

Workspace-bound callers create zones and fences under the workspace in their
trusted identity binding. Reads, writes, summaries, and collection deletion
use the stored workspace owner. A fence's `zone_id` can be a UUID or exact
foreign ID in the same workspace. The stored fence uses the zone UUID, and
PostgreSQL checks that both objects have the same owner. An operator editing an
owned fence resolves its zone using the fence's stored workspace. Delete local
fences before removing the zone they reference. Legacy geometry
with no owner is visible through unscoped operations. The zone transform and
zone-derived fence routes apply the workspace check to the requested zone.

Two workspace zones can share a partner's `foreign_id` and retain distinct
canonical UUIDs. The signed Dex audit includes two overlapping calibrations
with the same alias. Each workspace submits a local observation through its
own provider and verifies the geographic result against its own calibration.
Unscoped source lookup accepts an exact zone UUID or an unowned zone's
`foreign_id`. Legacy installations keep a single alias namespace for unowned
geometry.

### Geometry commit receipts

The Agent can read one snapshot of specific workspace zones and fences through
`GET /v2/geometry/configuration-revisions`. Supply 1 to 64 exact UUIDs using
repeated `zone_id` and `fence_id` parameters. Each resource kind can use a UUID
once. An unknown, foreign, or unowned UUID returns HTTP 404 for the entire
request.

Use the Agent's exact issuer and subject in `AUTH_SCOPE_BINDINGS_FILE` with its
`workspace_id` and `"geometry_revision_reader": true`. Grant that Agent role
`READ_ANY` on the exact `/v2/geometry/configuration-revisions` path. Broad
route rules and operator bindings do not grant commit readback.

Each current or deleted receipt records the Hub configuration transaction
that changed the named resource. It survives pruning the configuration outbox
and only advances when that resource has another commit. Owned resources
created before receipt tracking return `unrecorded` until a change is
recorded. The Hub publishes no installation-wide head through this endpoint.

For a current resource, `payload_sha256` is the lowercase hex SHA-256 of the UTF-8 bytes
of the persisted `payload` after PostgreSQL renders its `jsonb` value as text.
For example, the digest expression is
`encode(sha256(convert_to(payload::text, 'UTF8')), 'hex')`. Apply it to the
expected normalized Hub payload, including any persisted defaults and field
representations. Tombstones have a revision and omit the digest. A receipt
identifies committed content and remains valid evidence only for the versions
in that snapshot. Confirm the matching stream event separately before relying
on the Kafka processors to have applied the revision.

For a write receipt, send `X-Hub-Geometry-Receipt: true` with a zone or fence
POST, PUT, or exact DELETE. The request needs the same trusted workspace readback
grant and the ordinary write permission. The write and its receipt lookup share
one PostgreSQL transaction. The Hub sends the receipt headers after commit and
preserves the operation's usual JSON and status.

With a receipt-enabled PUT or DELETE, send the existing source identifier in
`X-Hub-Geometry-Expected-Foreign-Id`. PUT must carry that same `foreign_id`
in its body. The Hub compares it with the stored source as part of the write.
A different source on an owned live resource returns HTTP 412. Missing or
foreign targets return HTTP 404.

The success response contains `X-Hub-Geometry-Revision`. POST and PUT also
return `X-Hub-Geometry-Payload-Sha256` for the normalized persisted payload.
DELETE returns `X-Hub-Geometry-Deleted: true`. Its batch readback includes
`source_foreign_id` for deletions recorded with a source. Historical
tombstones without that field provide no source identity.

An identical protected PUT can return the exact existing receipt. If the
resource predates receipt tracking, the protected PUT creates a fresh
configuration outbox commit for the unchanged payload. A later write can
supersede an earlier receipt. Use the batch readback to compare current
revisions and digests.

On receipt-enabled POST and PUT, the Agent can also send
`X-Hub-Geometry-Source-Revision-Sha256` with its exact lowercase SHA-256
source revision digest. The current batch receipt exposes it as
`source_revision_sha256`. An identical protected PUT can record a new digest
by committing a new configuration revision for the same geometry. An
identical write without the header preserves prior evidence. A changed write
without the header clears it. Deletion receipts omit this digest.

## Live WebSocket subscriptions

Each workspace subscription binds to the verified token and expires with it.
The Hub checks the provider, any referenced trackables and fences, and local
source zones before projection and queueing. Foreign resource filters and
unresolved ownership fail closed. Workspace clients receive verified metadata
creates and updates, and deletes when the Hub captured the deleted row's owner
in the delete statement. Deletes found by cache reconciliation carry no such
owner. Workspace collision subscriptions require a matching Kafka decision
stamp, current ownership of both participants and the provider, and ownership
of explicitly filtered objects or projection zones. Unscoped subscriptions can
still receive legacy collision events.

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

## Signed workspace acceptance

The audit with two signed Dex workspace bindings and owned PostgreSQL rows
passed all 26 scenarios, including nine collection endpoint checks and
the live WebSocket checks for provider filters and location, motion, fence,
and metadata updates and deletes. The operator view confirmed that an
observation reached its own fence without creating membership in the other
workspace's overlapping fence. The broad role grants in this fixture let
requests reach workspace checks. A lookup for a foreign UUID can return HTTP
404 without disclosing whether the resource exists.
