# Architecture

The Hub gateway serves OMLOX REST, MQTT and WebSocket. Kafka carries location
observations, motion estimates and rule transitions. PostgreSQL stores the Hub
identity and configuration. Separate Hub processes consume committed records
and checkpoint processing state in Kafka.

Each processing stage can scale independently. Asset-keyed Kafka partitions
carry motion and geofence decisions to downstream consumers. Consumers can
project committed events directly into their own stores and publish their own
streams. The Hub stays out of application database writes, history indexing
and user WebSocket delivery. See the [spatial streaming design](../engineering/spatial-streaming-plan.md#end-to-end-scaling)
for the scaling targets and design rules.

## Metadata and configuration

The gateway loads the persisted Hub identity, zones, fences, trackables and
providers from PostgreSQL before serving traffic. Successful CRUD writes
refresh its immutable metadata snapshot. A periodic reconcile detects external
changes and also produces live `metadata_changes` notifications. The
configuration relay distributes database revisions to processors.

### Workspace ownership in spatial processing

PostgreSQL stores the workspace owner separately from the editable resource
payload. A FORMATION workspace uses its ID as its provider ID. Owned
trackables, zones and fences refer to the same workspace provider. The
database checks that trackable assignments and fence zone references stay
within that owner. Owned IDs retain their workspace binding after deletion so
the same ID cannot be assigned to a different workspace.
Include the ownership claims table in the Hub database backup so a restore
preserves those bindings. Retain the ownership schema during application
rollback once a workspace has claimed resources.

The configuration relay includes the owner in each changed row. The initial
PostgreSQL snapshot and subsequent Kafka revisions carry the same ownership.
The estimator checks the provider and trackable against that snapshot and
stores the owner with the estimate and its checkpoint. The geofence worker
uses the corresponding workspace's zone transforms and fence catalog, and
checks the owner again when a membership timer fires. A mismatched provider,
trackable, or checkpoint cannot advance an owned estimate.

The Kafka collision processor uses separate spatial indexes, pair keys and
checkpoints for each workspace. The estimate's workspace must agree with the
provider and trackable owners, and local coordinates use that workspace's
zone transforms. Samples from unowned data still use the legacy key space.

Keep the dedicated deployment profile until the REST, live delivery, and
partner-ingress isolation checks pass. For existing data adopted into a
workspace, use fresh stream and checkpoint state at cutover so retained
observations from the earlier unowned configuration cannot acquire authority
under the new owner.

## Kafka processing and delivery

The gateway validates REST, MQTT and WebSocket observations and writes them to
a Kafka topic keyed by origin Hub, provider and source. One transaction commits
the whole request. REST returns 204 after commit. WebSocket can return an
`accepted` message when the publisher supplies a request ID. MQTT PUBACK
confirms broker receipt. The
[Protobuf envelope](../specifications/events/observation.v1.proto) carries the
original payload, resolved location, transport, receive time and source
timestamp when supplied. Its content-derived ID is the same for exact retries
and indistinguishable repeated samples.

The Ingress Location Processor (`ingress-location-processor`) writes one
input per associated trackable to an asset input topic. Inputs from multiple
providers share a partition keyed by origin Hub and trackable ID. The worker
commits its consumed offsets and outputs in the same Kafka transaction.
Unassociated observations remain available in the observation log.

When the gateway restores recent committed observations, it rebuilds candidates
for each associated trackable. The provider location view keeps the latest
observation per source. Trackable reads and forced reprocessing use the retained
candidates for that trackable, even when another trackable shares the source.

The Location Kalman Filter Processor (`location-kalman-filter-processor`)
consumes asset inputs and emits estimates on the same partition number. It
uses receipt time when the source provides no timestamp and applies a
constant-velocity filter with position and velocity covariance. It filters
geographic motion in Earth-centered metric coordinates and local motion in
the source frame. Frame changes or gaps over 60 seconds reset the filter.
Estimates carry an asset sequence, source event ID and uncertainty. A
continuing estimate also carries the previous position and horizontal velocity.
Revision-aware estimates in a non-geographic frame include a WGS84 position
when the active configuration can transform the filtered estimate.

The processor commits estimates, state checkpoints and input offsets in one
Kafka transaction. Before processing an assigned partition, it restores the
compacted state and verifies that the checkpoint matches the input topic
generation and group offset.

When revision-aware selection is enabled, each replica starts with a
repeatable-read PostgreSQL snapshot and follows committed configuration
revisions in Kafka. It applies a complete revision by swapping its immutable
snapshot. A batch uses one snapshot without a PostgreSQL lookup. Candidate
state moves with the partition on reassignment. Estimates include the revision
and selected sample. A rule change can choose an older sample from another
source and reset the filter while the sequence advances. The next asset input
triggers selection under the current revision. Stationary-asset reevaluation,
post-ingress association changes, bounded event-time reordering and exact
replay of revision assignments still require additional processing.

### Decision processors

The Geofence Processor joins its own consumer group on the enriched-location
topic. Each worker indexes the current fence geometry and checks each estimate
against nearby fences and the trackable's active memberships. A trackable and
all its fence memberships stay with the estimate partition. A wide fence can
be evaluated independently by every worker with trackables in its coverage.
An update that leaves a fence's coverage can still drive its exit timer.
The worker waits for a complete configuration snapshot at least as recent as
the triggering estimate's revision. If its watcher cannot catch up within
the batch deadline, the worker leaves that batch's Kafka offsets uncommitted.

The optional Collision Processor consumes enriched locations for an independent
tracking area. It keeps an incremental spatial index and evaluates candidate
pairs in the same process. Only configured providers contribute samples.
An estimate that moves a trackable out of the configured provider set ends its
active contacts. Sample expiry also ends contacts. One replica owns all input
partitions for a tracking area, so overlapping contacts share one owner.
Choose separate site deployments for independently scalable collision workloads.

Both processors transactionally commit their checkpoints, transitions and
input offsets. Deadline records go back to the enriched-location topic with
a processor-specific Kafka header. Other consumers ignore them. This orders
geofence deadlines with other updates for that trackable's partition.
Collision deadlines use partition zero. The Collision Processor uses sample
versions to reject obsolete timers and handles estimates in the order Kafka
delivers them across the site partitions.

The configuration relay publishes changes to zones, fences, trackables and
location providers from a PostgreSQL outbox. It emits one revision per
committed transaction, including SQL inserts, updates and deletes. All
parts of a revision share a Kafka key and commit together in Kafka. If the
relay stops after that commit and before the database acknowledgement,
it may publish the same revision again. The Hub ID, revision number and
bundle digest identify those deliveries. The revision-aware estimator rejects
gaps and conflicting duplicates.

The transactional router, estimator, geofence and collision processors also
consume Kafka transaction markers. They advance the input offset through each
observed marker and commit any checkpoint frontier with that offset. Markers
never enter the domain decoder or change estimates, memberships, contacts or
deadlines. This keeps a caught-up worker restartable after Kafka removes the
last transaction from an idle partition. An input offset that expires before
the processor observes it still stops the worker for explicit recovery.

The Compose defaults give each Kafka event log a six-hour retention window
with independent overrides.

Each processor supervises its Kafka session and any PostgreSQL configuration
watch as one unit. On a recoverable failure it closes those clients and opens
a new session. The replacement uses the same group, transaction identity, and
checkpoint topics. Liveness stays available during this recovery. Readiness
tracks whether the worker has started a session after its dependency checks.

### Gateway delivery

Each gateway reads every partition of its configured delivery topics for its
own subscribers. It reconstructs recent provider locations and trackable
motions after restart. Fence membership reads at the gateway are updated by
live transitions and may be incomplete after a restart. MQTT and WebSocket
subscriptions provide live delivery. Kafka retention is available to internal
consumers and replay tools.

The gateway serves `/healthz` while it waits for startup dependencies.
`/readyz` reflects whether the gateway can serve requests. During detected
Kafka interruptions, new requests receive HTTP 503 and existing subscribers
wait for delivery to resume. The gateway reconnects at the next unapplied
offset of each partition while preserving its in-memory state. Replaced
topics, changed partitions or offsets outside retention block delivery and
require operator action. The receiver logs the topic or offset that needs
attention.

The gateway uses separate position and discrete-event queues for WebSocket
delivery. Position frames coalesce under load. A connection can drop discrete
messages when its entire queue fills. MQTT publishes with ordered worker
queues keyed by provider/source or trackable, with a separate worker for
discrete events when multiple workers are configured.

## Observability

The Hub exports OpenTelemetry signals through OTLP. The local monitoring
stack uses the OpenTelemetry Collector, Prometheus, Alertmanager and Perses.
Track accepted observations, worker service and commit time, replay restore,
gateway lag and subscriber drops in the
[monitoring guide](../deploy/observability/README.md). Use committed Kafka
records for exact reconciliation.

The gateway exposes authenticated `/debug/runtime/drops` diagnostics and,
with `PPROF_ENABLED=true`, `/debug/pprof/*`. Asset, provider, zone and fence
IDs appear in traces and structured logs so metric labels stay bounded.

## RPC Control Plane
1. A client calls `GET /v2/rpc/available` or `PUT /v2/rpc` over HTTP.
2. REST auth verifies the bearer token and route-level access.
3. The RPC bridge applies method-level authorization for discovery or invocation.
4. The bridge looks up the method in a unified registry containing:
   - hub-owned local methods
   - MQTT-discovered external handlers
5. The bridge either:
   - handles the method locally
   - forwards it to MQTT
   - or does both and aggregates responses
6. The bridge returns a JSON-RPC result or JSON-RPC error payload to the HTTP caller.

Built-in identify behavior:
- `com.omlox.identify` returns the persisted hub label as its `name`
- `com.omlox.identify` also returns the stable persisted `hub_id`

Trust boundaries:
- HTTP clients talk to the hub, not directly to MQTT devices
- MQTT is restricted to the hub and trusted device/adaptor components
- the hub is the policy, audit, and handler-selection boundary for control-plane actions

## Proximity resolution

REST, WebSocket and MQTT proximity submissions resolve their source to an
RFID or iBeacon zone by ID or foreign ID. The gateway checks the zone's
position and configured minimum confidence. It creates a WGS84 location
with the zone's position and floor, then stores the original proximity and
resolved location in one observation record. The gateway and trackable
processors use that committed observation for delivery and estimation.

## WebSocket protocol

The [WebSocket companion specification](../specifications/omlox/websocket.md)
covers the endpoint, topic payloads and subscriptions. With auth enabled,
messages authenticate through `params.token` and use topic-specific permissions.
Collision subscriptions require a configured gateway collision topic.
