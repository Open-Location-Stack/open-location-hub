# Consume Kafka motion and geofence events

The [Protocol Buffers schema](observation.v1.proto) defines v1 messages for the
Hub's Kafka pipeline. Consume committed motion and geofence events for durable
application work such as current-state projection and visit history.
Use live OMLOX subscriptions for display and monitoring. The gateway may
coalesce pending position updates for a subscriber.

The table gives the default topics for a FORMATION projector. If your deployment
overrides the names, use the same names in the projector configuration and
Kafka topic permissions.

| Topic | Value | Key components in order |
| --- | --- | --- |
| `location-hub.motion-estimates.v1` | `locationhub.stream.v1.MotionEstimate` | Hub ID, trackable ID |
| `location-hub.fence-transitions.v1` | `locationhub.stream.v1.FenceTransition` | Hub ID, fence ID, trackable ID |

Keys concatenate UTF-8 strings. Each component starts with its byte length
encoded as an unsigned Protocol Buffers varint. The payload is a serialized
message without a size prefix. Read both topics with `read_committed`. The
motion topic also carries internal timer records. Skip a record before
decoding its value when any of these header keys is present:

- `location-hub.geofence-deadline`
- `location-hub.collision-deadline`
- `location-hub.collision-sample-deadline`

Motion messages carry the estimate ID, contributing input ID, Hub and trackable
IDs, per-trackable sequence, and the optional Hub configuration revision.
Use configured spatial processors for revision-aware integration.
`location_json` contains an OMLOX Location object with provider, source,
position, CRS, and available floor and observation timestamps. Local
coordinates use the source zone's frame. When the transform is available,
`wgs84_position` supplies the WGS84 longitude, latitude, and optional altitude
of the same estimate, using the zone transform from its configuration
revision. Geographic estimates already carry their WGS84 position in
`location_json`. Keep an unprojected local estimate in its native frame
until a matching transform is available.

Fence transitions carry their own event and cause IDs, an entry or exit kind,
and an embedded fence observation. Use the observation for the originating
estimate ID, Hub ID, fence ID, trackable ID, asset sequence, configuration
revision, and location and fence JSON. For dwell, use the transition's
`entered_at_unix_nano` and `occurred_at_unix_nano`. An exit emitted by a
timer can reference an earlier estimate.

Event IDs are 32 bytes. Keep the upstream event and estimate IDs through
retries and correlate fence transitions with their causal motion and applied
configuration. Kafka orders records within each topic partition. The two
topics can deliver their records in either order. When replacing an ephemeral
broker or resetting estimator state, establish a new source epoch before
using sequence numbers for ordering.

Bind Hub, provider, trackable and fence IDs to authorized FORMATION
workspace resources before applying an event. Kafka credentials constrain
which topics and consumer groups a worker can use. The FORMATION binding
controls which workspace resources it may access.

See the [Kubernetes deployment guide](../../deploy/kubernetes/README.md#formation-event-reader)
for the projector's read permissions and the
[Hub architecture](../../docs/architecture.md#kafka-processing-and-delivery)
for partition ownership and checkpoint recovery.
