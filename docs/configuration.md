# Configuration

All runtime configuration is environment-driven.

Runtime lifecycle behavior:
- the hub process runs from a single signal-aware root context created from `SIGINT` and `SIGTERM`
- startup failures return structured process errors instead of panicking during early config or logger initialization
- graceful shutdown uses a bounded timeout so HTTP shutdown and internal event-publisher fan-out can complete deterministically after a stop signal

## Core
- `HTTP_LISTEN_ADDR` (default `:8080`)
- `HTTP_REQUEST_BODY_LIMIT_BYTES` (default `4194304`)
- `LOG_LEVEL` (default `info`)
- `HUB_ID` (optional UUID bootstrap or reset value for the persisted hub identity)
- `HUB_LABEL` (optional bootstrap or reset value for the persisted human-readable hub label)
- `RESET_HUB_ID` (`true`/`false`, default `false`; when `true`, overwrite stored hub metadata with explicitly supplied env values)
- `POSTGRES_URL` (default `postgres://postgres:postgres@localhost:5432/openrtls?sslmode=disable`)
- `MQTT_BROKER_URL` (default `tcp://localhost:1883`)
- `MQTT_HANDLER_WORKERS` (positive integer, default `4`)
- `MQTT_HANDLER_BUFFER` (positive integer, default `1024`)
- `MQTT_PUBLISH_WORKERS` (positive integer, default `16`)
- `MQTT_TRUSTED_LOCATION_PROVIDERS` (optional comma-separated exact workspace provider IDs for scoped MQTT location ingress)
- `WEBSOCKET_WRITE_TIMEOUT` (duration, default `5s`)
- `WEBSOCKET_READ_TIMEOUT` (duration, default `1m`)
- `WEBSOCKET_PING_INTERVAL` (duration, default `30s`)
- `WEBSOCKET_OUTBOUND_BUFFER` (default `256`)
- `EVENT_BUS_SUBSCRIBER_BUFFER` (default `1024`)
- `PPROF_ENABLED` (`true`/`false`, default `false`)
- `PPROF_MUTEX_PROFILE_FRACTION` (default `0`; `0` disables mutex contention sampling)
- `PPROF_BLOCK_PROFILE_RATE` (default `0`; `0` disables block profiling)

Hub metadata bootstrap behavior:
- the hub persists one durable metadata row in Postgres containing the stable `hub_id` and operator-facing label
- on first startup, `HUB_ID` seeds that row when provided; otherwise the hub generates a UUIDv7
- on first startup, `HUB_LABEL` seeds that row when provided; otherwise the hub defaults to the machine hostname and falls back to `open-location-hub` if hostname lookup is unavailable
- on later startups, the stored row is the source of truth when `HUB_ID` and `HUB_LABEL` are omitted
- if supplied env values disagree with the stored row, startup fails with a clear mismatch error unless `RESET_HUB_ID=true`
- when `RESET_HUB_ID=true`, only explicitly supplied values overwrite the stored row; omitted fields are preserved

HTTP request decoding behavior:
- JSON request bodies are capped by `HTTP_REQUEST_BODY_LIMIT_BYTES` before decode work proceeds
- the REST/RPC handler layer accepts exactly one JSON document per request body and rejects trailing JSON tokens
- unknown JSON object fields remain allowed so forwards-compatible clients are not rejected solely for extension data

### Trusted MQTT location ingress

With `AUTH_SCOPE_BINDINGS_FILE` configured, the Hub accepts no MQTT
observations until `MQTT_TRUSTED_LOCATION_PROVIDERS` names the allowed
workspace providers. Each provider ID must be one literal MQTT topic level.
The Hub subscribes to `/omlox/json/location_updates/pub/<provider_id>` for
each configured provider. Locations require an explicitly named trackable
assigned to that workspace provider. Local coordinate sources must resolve
within the workspace. Proximity ingest is unavailable in this mode because
the OMLOX proximity payload has no explicit trackable field.

The Hub trusts the configured broker to authenticate each adapter and enforce
a publish-only grant on its exact location topic. Restrict partner accounts
from subscribing to Hub output topics and from publishing or subscribing to
RPC or other workspace topics. Use an authenticated, protected connection
between the Hub and broker. Install the ACLs and clear any retained ingress
observations before enabling this allowlist. Partners should publish new
observations without retention.

### Explicit trackable addressing

Set `HUB_EXPLICIT_TRACKABLE_PROVIDERS` to the comma-separated IDs of providers
that multiplex independent assets. The Helm setting is
`observations.explicitTrackableProviders`. Leave the list empty for ordinary
OMLOX provider association. The gateway and Kafka router must use the same
list.

For each configured provider, a location must name one assigned canonical
trackable UUID. Proximity payloads carry no trackable ID, so the Hub rejects
them for these providers. The gateway rejects a batch containing any policy
violation before admitting any of its observations. During committed raw
replay, the gateway and router skip records that fail this policy and record
`explicit_trackable_rejected`.

Enable the setting before admitting a new provider. For an existing provider,
verify that its retained state came from explicitly addressed observations, or
use fresh observation streams, derived streams and processor state at the
cutover. Estimates and checkpoints from implicit association can contain a
position selected from another asset. Workspace authorization is a separate
requirement.

### Kafka ingest and gateway

Set `KAFKA_SHADOW_BROKERS` to a comma-separated list of Kafka `host:port`
addresses for the Kafka gateway and processors. Provision `KAFKA_SHADOW_TOPIC`
(default `location-hub.observations.v1`) and `KAFKA_ESTIMATE_TOPIC` before
starting the API. The Hub validates the entire request and accepts up to
1,024 observations per batch. Four bounded producers commit batches with
all in-sync replicas. REST returns 204 after commit. A full queue, failed
append, or unconfirmed commit returns 503. Keep the original payload on retry.

Run the Ingress Location Processor and Location Kalman Filter Processor to
produce trackable motion. Point
`KAFKA_GATEWAY_FENCE_TOPIC` and `KAFKA_GATEWAY_COLLISION_TOPIC` at the
transition streams when those processors are deployed. The gateway
reads committed records and rebuilds recent provider and trackable
locations after restart within the configured state TTL. Discrete event
delivery starts at the committed tail. Subscriber replay cursors and
reconstruction of existing fence memberships remain follow-up work.

Use Perses stages `kafka_ingress`, `kafka_ingress_commit`, and
`stream_delivery` to compare acceptance rate, commit duration, and gateway
lag and service time. `stream_projection_restore` separates startup work
from live delivery.

The broker connection verifies TLS by default. Use `KAFKA_SHADOW_CA_FILE` for a
private CA. Set `KAFKA_SHADOW_CLIENT_CERT_FILE` and
`KAFKA_SHADOW_CLIENT_KEY_FILE` together for mTLS, or supply
`KAFKA_SHADOW_USERNAME` and `KAFKA_SHADOW_PASSWORD` for SCRAM-SHA-256. Use
`KAFKA_SHADOW_SCRAM_MECHANISM=SCRAM-SHA-512` for a Strimzi SCRAM listener. Use
`KAFKA_SHADOW_INSECURE_LOCAL=true` only with the isolated development broker.
The local Compose overlay defaults every event log to six hours (21,600,000
milliseconds). Set `KAFKA_LOG_RETENTION_MS` to change the shared default, or
`KAFKA_SHADOW_RETENTION_MS` to override the observation log alone. Retention
uses broker append time and expires whole Kafka segments. These settings
apply at topic creation. Use the broker's provisioning workflow to change
existing topics.

The API principal needs Write on observations, Read on each subscribed
topic, and Kafka transaction access under the `location-hub.ingress.`
prefix. The Helm broker chart grants these permissions.

### Worker health and recovery

Set `HUB_WORKER_HEALTH_ADDR` to bind a private HTTP listener for the Ingress
Location Processor, Location Kalman Filter Processor, Geofence Processor,
Collision Processor, or configuration relay. `GET /healthz` reports process
liveness even while dependencies are unavailable. `GET /readyz` returns 503
until the dependency checks pass and a worker session starts. It returns 503
again when a session ends and while the worker reconnects. Consumer group
partition assignment and checkpoint restore take place inside the session.
Readiness does not report whether each partition has caught up.

A transient Kafka, PostgreSQL, or network error closes the session and opens
fresh connections after a jittered delay. This includes Kafka broker
disconnects reported during a consumer group poll. Backoff grows from 250
milliseconds to 10 seconds and stops on shutdown. The new session resumes
from the committed group offsets and checkpoint stores. An expired offset,
incompatible checkpoint, invalid configuration, or authentication failure
ends the worker session and requires operator action.

### Ingress Location Processor

Start `open-location-hub ingress-location-processor` as a separate process. It uses the same
`KAFKA_SHADOW_*` connection settings. Provision `KAFKA_ASSET_INPUT_TOPIC`
(default `location-hub.asset-inputs.v1`) and grant the worker read access to the
observation topic, write access to the output topic, and Kafka permissions for
its consumer group and transactional ID. `KAFKA_ASSET_ROUTER_GROUP` defaults to
`location-hub.ingress-location-processor.v1`. Set `KAFKA_ASSET_ROUTER_INSTANCE` to a unique
instance name when colocating workers on one host. Otherwise use the hostname.
Use the same group across replicas. The processor stops when a committed offset
has expired, so the operator can establish a new processing boundary explicitly.

For Compose startup, see the [local Kafka guide](../local-hub/README.md).
`KAFKA_ASSET_INPUT_RETENTION_MS` overrides the local six-hour default before topic
creation. The observation and asset input topics have independent retention.

### Location Kalman Filter Processor

Start `open-location-hub location-kalman-filter-processor` after Kafka and the
Ingress Location Processor. It uses `KAFKA_SHADOW_*` connection
settings, `KAFKA_ASSET_INPUT_TOPIC` as input and `KAFKA_ESTIMATE_TOPIC`
(`location-hub.motion-estimates.v1`) as its output. The estimator writes current
filter state to `KAFKA_ESTIMATOR_STATE_TOPIC`
(`location-hub.estimator-state.v1`). Provision all three topics with equal,
fixed partition counts. The checkpoint topic requires `cleanup.policy=compact`.
It serves as a current-state store across idle periods. The estimate event log
defaults to six-hour retention in Compose, adjustable through
`KAFKA_ESTIMATE_RETENTION_MS`.

Use a dedicated checkpoint topic per estimator deployment. The consumer group
name is the checkpoint topic followed by `.estimator`. Set
`KAFKA_ESTIMATOR_INSTANCE` when two replicas share a hostname. Otherwise the
hostname uniquely identifies the producer within the group. Grant the worker
write access to the estimate topic, read and write access to the checkpoint
topic, read access to the input topic, and access to the group and its
transactional IDs. The worker verifies the checkpoint topic's configuration.
A new deployment starts at the earliest retained input. An existing deployment
stops on an expired offset or an incompatible checkpoint frontier. Restore an
aligned input and state generation or bootstrap a new checkpoint topic from an
explicitly chosen retained input range before resuming.

Set `HUB_CONFIG_READ_URL` to enable revision-aware selection. Use a dedicated
PostgreSQL role with read access to `hub_metadata`, `hub_config_head`,
`trackables`, `providers`, and `zones`. Supply the persisted `HUB_ID` and give the
worker read access to `KAFKA_CONFIG_TOPIC`. Each replica loads a consistent
snapshot and follows the same committed configuration topic. If its watch
falls behind the PostgreSQL head for `HUB_CONFIG_MAX_STALE` (default `30s`),
it closes the session and opens a fresh snapshot. Invalid configuration or a
database revision that moved backwards requires operator action.

Use fresh checkpoint and output topics when first enabling this mode.
Replicas must use the same mode, topic names and candidate lifetimes.
Location and proximity candidate lifetimes use `STATE_LOCATION_TTL` and
`STATE_PROXIMITY_TTL`. Each asset retains up to 128 provider/source candidates
and 512 KiB of candidate bytes. Excess candidates are counted as
`candidate_limit` when they produce no estimate.

### Geofence Processor

Run `open-location-hub geofence-processor`.
Set `HUB_ID` and `HUB_CONFIG_READ_URL` to the same Hub and read-only
configuration database used by the Location Kalman Filter Processor. The
reader also needs access to zones and fences. The configuration relay must
publish to `KAFKA_CONFIG_TOPIC`.

The processor waits up to five seconds per fetched batch for its watcher to
reach the input motion estimate's configuration revision. A shorter
`HUB_CONFIG_MAX_STALE` reduces that wait. A timeout ends the session before
the batch commits. The worker opens a fresh session and retries from the
committed offsets.

| Setting | Default | Use |
| --- | --- | --- |
| `KAFKA_ESTIMATE_TOPIC` | `location-hub.motion-estimates.v1` | Reads enriched locations and appends timer records to the original partition. |
| `KAFKA_FENCE_TRANSITION_TOPIC` | `location-hub.fence-transitions.v1` | Stores entry and exit events. |
| `KAFKA_FENCE_STATE_TOPIC` | `location-hub.geofence-state.v1` | Compacted checkpoints for the geofence consumer group. |
| `KAFKA_FENCE_INSTANCE` | Hostname | Unique transaction identity when replicas share a hostname. |

Provision equal partition counts for the estimate, transition and checkpoint
topics. Grant the processor read and write access to the estimate topic for
deadline records. Configure the gateway's `KAFKA_GATEWAY_FENCE_TOPIC` to the
transition topic for public delivery. In Compose, use
`KAFKA_FENCE_TRANSITION_RETENTION_MS` to override the default retention.

### Optional UWB Collision Processor

Run `open-location-hub collision-processor`.
Use the same configuration reader as the Geofence Processor. Set
`KAFKA_COLLISION_PROVIDER_IDS` to the comma-separated provider IDs for one
independent tracking area. The worker consumes the site's enriched-location
topic and filters estimates by provider. It performs candidate lookup and
contact evaluation in the same process, with a separate spatial index and
pair state for each verified workspace. Site-local locations need control
points in a zone owned by the same workspace so the processor can project
them to WGS84. Combined radius and exit tolerance is limited to 1,000 m per
sample.

| Setting | Default | Use |
| --- | --- | --- |
| `KAFKA_ESTIMATE_TOPIC` | `location-hub.motion-estimates.v1` | Enriched locations, plus collision deadline records. |
| `KAFKA_COLLISION_STATE_TOPIC` | `location-hub.collision-state.v1` | Compacted current samples, contacts and input offsets. |
| `KAFKA_COLLISION_TRANSITION_TOPIC` | `location-hub.collision-transitions.v1` | Stores contact events. |
| `KAFKA_COLLISION_INSTANCE` | Hostname | Transaction instance identity. |

Use one active replica per site topic. The estimate, state and transition
topics require equal partition counts. The estimate topic requires
`message.timestamp.type=LogAppendTime`. Set `COLLISION_STATE_TTL` (default
`2m`) to control how long a sample stays active. Assign the processor read and write
permissions on the estimate topic and use `KAFKA_GATEWAY_COLLISION_TOPIC` to
expose events. In Compose, use `KAFKA_COLLISION_TRANSITION_RETENTION_MS` to
override retention. Verify the processor meets the site latency target at
peak traffic.

The new processor can restore an unchanged legacy deployment's collision
checkpoints and offsets. For an existing site adopting metadata into owned
workspaces, start a fresh collision state and transition generation alongside
the new observation and estimate generation. When reverting to a worker
that predates workspace ownership, retain the owned topics for recovery and
use a separate legacy generation. Workspace WebSocket subscribers receive
decisions carrying their verified workspace stamp when both participants
and their provider still belong to the workspace.

### Configuration relay

Apply the database migrations and start the Hub once to initialize its persisted
identity. Run `open-location-hub config-relay`. The relay requires access to `POSTGRES_URL`,
uses the `KAFKA_SHADOW_*` connection settings, and publishes to
`KAFKA_CONFIG_TOPIC` (`location-hub.configuration.v1`). Grant it Kafka write
permissions on that topic and on its transactional ID,
`location-hub.config-relay.<hub-id>`. Run one relay per Hub identity.

`KAFKA_CONFIG_RETENTION_MS` overrides the common event-log retention for that
topic. `HUB_CONFIG_HISTORY` controls how long PostgreSQL retains already
published outbox rows and defaults to `6h`. Unpublished revisions are held
through a broker outage and delivered in revision order after recovery.

## Gateway state and delivery

- `STATE_LOCATION_TTL` (default `10m`) and `STATE_PROXIMITY_TTL` (default `5m`) control the lifetime of gateway projections and the candidate lifetimes for revision-aware motion selection. The gateway uses the location TTL for all trackable motions.
- `METADATA_RECONCILE_INTERVAL` (default `30s`) controls how often the gateway checks PostgreSQL for metadata changes.
- Inbound MQTT callbacks share a bounded queue. When it fills, the gateway drops incoming work and records `stage=mqtt_handler` and `reason=queue_full`. MQTT QoS 1 confirms receipt by the broker.
- Outbound MQTT workers use `EVENT_BUS_SUBSCRIBER_BUFFER` slots per worker and preserve provider/source or trackable order. With multiple workers, one is reserved for discrete events.
- WebSocket uses separate gateway queues for position and discrete events. Each connection allows `WEBSOCKET_OUTBOUND_BUFFER` position frames and reserves another 25 percent of that capacity, rounded down with a minimum of one slot, for discrete frames and responses. Positions coalesce at their limit. Discrete frames can drop when the full queue is occupied.
- The Perses Realtime Delivery dashboard and `/debug/runtime/drops` show subscriber drops.
- `PPROF_ENABLED=true` enables authenticated `/debug/pprof/*` handlers. The mutex and block profiler settings control sampling for local performance investigations.

## RPC

- `RPC_TIMEOUT` (default `5s`) is the request-response timeout when a client omits `_timeout`.
- `RPC_ANNOUNCEMENT_INTERVAL` (default `1m`) controls retained MQTT availability announcements for Hub-owned methods.
- `RPC_HANDLER_ID` (default `open-location-hub`) identifies Hub-owned methods. Clients can set `_handler_id` to target the Hub.
- `com.omlox.identify` returns the persisted Hub label as `name` and the stable `hub_id`.

## Proximity resolution

`PROXIMITY_RESOLUTION_ENTRY_CONFIDENCE_MIN` (default `0`) sets the minimum
accepted confidence. An RFID or iBeacon zone can override it through
`Zone.properties.proximity_resolution`. With a positive threshold, the
observation must include confidence in its properties. Each accepted
observation is resolved to the named zone's WGS84 position and floor.
Kafka ingress resolves observations independently.

## Auth
- `AUTH_ENABLED` (`true`/`false`, default `true`)
- `AUTH_MODE` (`none|oidc|static|hybrid`, default `none`)
- `AUTH_ISSUER` (OIDC issuer URL)
- `AUTH_AUDIENCE` (comma-separated)
- `AUTH_ALLOWED_ALGS` (comma-separated, default `RS256`)
- `AUTH_STATIC_PUBLIC_KEYS` (comma-separated PEM blocks or JWKS URLs)
- `AUTH_CLOCK_SKEW` (duration, default `30s`)
- `AUTH_OIDC_REFRESH_TTL` (duration, default `10m`). Refresh age for remote signing keys, including configured JWKS URLs.
- `AUTH_HTTP_TIMEOUT` (duration, default `5s`). Total time for one remote signing key refresh, including discovery in OIDC mode.
- `AUTH_PERMISSIONS_FILE` (YAML path, default `config/auth/permissions.yaml`)
- `AUTH_SCOPE_BINDINGS_FILE` (optional JSON path for trusted issuer/subject bindings, requires enabled JWT authentication and configured issuer and audience)
- `AUTH_ROLES_CLAIM` (JWT claim used for role extraction, default `groups`)
- `AUTH_OWNED_RESOURCES_CLAIM` (JWT object claim for owned resource IDs; see `docs/auth.md` for format and usage)

See [docs/auth.md](auth.md) for the auth model, Dex setup, permissions, and trusted identity bindings.

## Telemetry
- `OTEL_ENABLED` (`true`/`false`, default `false`)
- `OTEL_METRICS_ENABLED` (`true`/`false`, default `true` when telemetry is enabled)
- `OTEL_TRACES_ENABLED` (`true`/`false`, default `true` when telemetry is enabled)
- `OTEL_LOGS_ENABLED` (`true`/`false`, default `true` when telemetry is enabled)
- `OTEL_EXPORTER_OTLP_ENDPOINT` (base OTLP HTTP endpoint such as `http://localhost:4318`)
- `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` (optional full traces endpoint override)
- `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` (optional full metrics endpoint override)
- `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` (optional full logs endpoint override)
- `OTEL_EXPORTER_OTLP_HEADERS` (comma-separated `key=value` headers for collector auth or routing)
- `OTEL_EXPORTER_OTLP_INSECURE` (`true`/`false`, default `false`)
- `OTEL_EXPORTER_OTLP_TIMEOUT` (duration, default `10s`)
- `OTEL_METRIC_EXPORT_INTERVAL` (duration, default `30s`)
- `OTEL_METRIC_EXPORT_TIMEOUT` (duration, default `10s`)
- `OTEL_TRACE_SAMPLE_RATIO` (number between `0` and `1`, default `1`)
- `OTEL_SERVICE_NAME` (default `open-location-hub`)
- `OTEL_SERVICE_VERSION` (optional override for release tagging)
- `OTEL_DEPLOYMENT_ENVIRONMENT` (optional deployment environment label such as `local-demo` or `production`)
- `OTEL_DEBUG_IDENTIFIERS` (`true`/`false`, default `false`)

Telemetry behavior:
- the Hub exports OTLP metrics, traces and logs to a collector
- `service.name`, `service.version`, `deployment.environment.name`, and the persisted `hub.id` are attached to the OTel resource when available. Each process has a unique `service.instance.id` unless explicitly supplied as an OpenTelemetry resource attribute.
- invalid telemetry configuration fails startup only when telemetry is enabled
- metrics are intentionally low-cardinality and are labeled only with bounded dimensions such as transport, signal type, stage, feature, and outcome
- entity identifiers such as `trackable_id`, `provider_id`, `zone_id`, `fence_id`, and collision pair identifiers are emitted on spans and structured logs for drill-down, not on normal metric series
- runtime metrics cover ingest acceptance and commit duration, processor service and wait time, checkpoint recovery, MQTT and WebSocket publication, subscriber drops, metadata reconciliation, auth and RPC outcomes
- the [local Kafka monitoring profile](../deploy/observability/README.md) sends OTLP metrics to Prometheus via a private Collector and provisions Perses dashboards from Git. Other deployments can configure trace and log exporters as well.

## RPC Security Defaults

For production deployments:
- keep `AUTH_ENABLED=true`
- treat `GET /v2/rpc/available` as sensitive because it reveals reachable control functions
- use per-method RPC permissions in the auth registry to control who may invoke which methods
- grant `com.omlox.core.xcmd` only to tightly controlled operator or automation roles
- keep direct MQTT broker access limited to the hub and trusted device/adaptor components
