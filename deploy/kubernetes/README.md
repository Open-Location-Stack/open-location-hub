# Deploy Open Location Hub on Kubernetes

Use [deploy.sh](deploy.sh) with an explicit Kubernetes context, a prepared
namespace and one Hub per namespace. The Hub chart runs the gateway,
configuration relay, Ingress Location Processor and Location Kalman Filter
Processor as separate deployments. Enable geofence and collision processing
for deployments that use them. The installer runs the embedded Goose
migrations before rollout and checks gateway readiness. PostgreSQL and Kafka
have independent lifecycles and separate Helm releases.

## Plan worker capacity

The chart uses one replica each for the gateway and configuration relay.
Set `kafka.routerReplicas`, `kafka.estimatorReplicas` and
`kafka.fenceReplicas` independently to distribute each stage's consumer
group partitions. Keep the matching topic partition counts fixed within a
deployment generation. After reassignment, a processor restores the state
and offsets for its assigned partitions. Use one active Collision Processor
per independent tracking area.

Size for the busiest partition as well as total traffic. One provider and
source carrying many trackables can concentrate load at ingress even as
downstream processors spread work by trackable. Use the
[monitoring guide](../observability/README.md) to check lag, recovery and
subscriber queues. See the [spatial streaming design](../../engineering/spatial-streaming-plan.md#partition-ownership)
for the ownership and scale limits of each stage.

## Prepare the stack

Set the deployment identity and the app configuration.

```bash
export KUBE_CONTEXT=my-cluster
export HUB_NAMESPACE=location-hub
export HUB_VALUES=deploy/kubernetes/examples/hub.yaml
export HUB_IMAGE='<registry>/<repository>:<release>@sha256:<digest>'
export HUB_ID='<persisted-lowercase-hub-uuid>'
export DB_BINDING_ID='<stable-stack-database-id>'
```

Copy the example values and set the identity provider, MQTT broker,
network peers and optional HTTPS ingress to the stack's endpoints.
The namespace needs its own OIDC or static key configuration and a
Secret with `permissions.yaml`. Supply the MQTT URL in the configured
Secret under `url`. Define permitted egress to PostgreSQL, Kafka, MQTT,
your identity provider and your Collector as needed. Give the ingress
controller access to the API port. For a shared Collector, set
`telemetry.metricsEndpoint` to its OTLP metrics URL and
`telemetry.deployment` to the stack name.

For a shared Hub, set `auth.workspaceBindings: true` and add
`scope-bindings.json` to the Secret named by `auth.filesSecret`. Supply the
exact issuer and audience in `auth.issuer` and `auth.audience`. The
[auth guide](../../docs/auth.md) describes the binding file.

If partners send observations over MQTT, configure broker credentials and
exact publish ACLs for their provider's location input topic before setting
`mqtt.trustedLocationProviders`. Give partner credentials write access only
to their assigned input topic. Follow the [MQTT guide](../../specifications/omlox/mqtt.md)
for the broker trust boundary.

The script reads and stores an immutable database binding in the target
namespace. If `DB_MODE` is omitted it uses the recorded mode, or selects
external when existing database Secret names are supplied. Otherwise it
selects managed. Any failed check stops the release. The database also
stores a binding with its Hub UUID, and the API and relay verify it
before startup. Keep the ConfigMap with the installation's records.
A rebind or move needs a database migration. The script records the
managed Cluster UID after readiness so a missing or replaced Cluster
does not cause an empty replacement database to be installed.

## Reuse an existing PostgreSQL database

Select a dedicated writable database on PostgreSQL 17 or newer with a
current patch from the database owner. Connect directly to the writable
primary for database preparation so the migration can hold a session
lock. Set `DB_NAME` if the database is
named differently from `location_hub`. Provision three separate login
roles. The migration role owns the database and the Hub's existing
tables when adopting an earlier installation. The runtime and relay
roles need connection and schema usage with no CREATE privilege. The
migration job grants the table privileges required by each role.

Provision the namespace-local connection Secrets, each with a
`POSTGRES_URL` containing its role credentials, database name and
`sslmode=verify-full`. With a private CA, set `DB_CA_SECRET` and include
`sslrootcert=/etc/location-hub/postgres/ca.crt` in each URL. Supply the CA at
key `ca.crt`. Set `DB_MIN_VERSION_NUM` to enforce the minimum patch agreed
with the database owner.

```bash
export DB_RUNTIME_SECRET=existing-hub-runtime
export DB_MIGRATION_SECRET=existing-hub-migration
export DB_RELAY_SECRET=existing-hub-relay
deploy/kubernetes/examples/reuse-postgresql.sh
```

For existing Kafka, use the broker addresses and a Kafka credential Secret for each enabled workload
in the Hub values. Provision the corresponding topic, consumer group and
transactional ID permissions. The Secret keys are `username` and `password` unless the
username is supplied via the role's `kafka.usernames` entry. Provision the
topics beforehand and apply an independent retention override per event
topic when needed. The defaults match the managed Kafka chart. Omit
`KAFKA_VALUES` to use existing Kafka. To provision Kafka alongside an
existing PostgreSQL database, set `KAFKA_VALUES` before running the same
script.

## Provision PostgreSQL and Kafka

Install the CloudNativePG and Strimzi operators and their CRDs first.
The example uses a three-instance PostgreSQL cluster across zones
with a synchronous standby and a Barman Cloud ObjectStore for WAL and
backups. Prepare the StorageClass, ObjectStore and the Barman Cloud
plugin separately. Populate three namespace-local `kubernetes.io/basic-auth`
Secrets with `username` and `password` for the chart's named PostgreSQL
roles. The default Secret names are `location-postgres-migration`,
`location-postgres-runtime` and `location-postgres-relay`. The script looks
up and mounts the CloudNativePG CA Secret after provisioning.

```bash
export PG_VALUES=deploy/kubernetes/examples/postgres.yaml
export KAFKA_VALUES=deploy/kubernetes/examples/kafka.yaml
export PG_IMAGE='<current-cloudnative-pg-postgresql-image-with-digest>'
deploy/kubernetes/examples/create-postgresql.sh
```

For a new cluster, the installer checks the image tag against PostgreSQL's
current stable version feed. `POSTGRES_VERSIONS_FILE` can supply a copy of
that feed from release CI. Use an approved image with the tag and digest in
production. Reruns retain the existing PostgreSQL major. A change of major
requires its own database maintenance operation. Use a stable CloudNativePG
operator that supports the chosen PostgreSQL major.
[PostgreSQL version feed](https://www.postgresql.org/versions.json) ·
[CloudNativePG releases](https://cloudnative-pg.io/releases/)

The managed Kafka example uses Strimzi, a private TLS listener and
SCRAM-SHA-512 with a distinct principal for each role. Kafka event topics
default to `kafka.logRetentionMs=21600000` (six hours). Override individual
logs in `kafka.topicRetentionMs` using the keys in `kafka.topics`. The
estimator, geofence and collision checkpoint topics use compaction.
Broker resources and topic declarations remain outside the application release.

Set `kafka.configReaderSecret` to enable revision-aware selection. Its
`POSTGRES_URL` key should use a dedicated read-only role with the table access
described in the [configuration guide](../../docs/configuration.md#location-kalman-filter-processor).
The processors use `kafka.configMaxStale` as their configuration freshness grace.
Choose fresh estimate and checkpoint topic names on the first rollout of this
mode, and provision the same names in the managed Kafka values.

Set `kafka.fenceReplicas` to run the Geofence Processor. It consumes
`kafka.topics.estimates` directly and uses the configuration reader secret
for zones, fences and locating rules. The chart provisions its state and
transition topics alongside the enriched-location topic with matching fixed
partition counts. The gateway subscribes to fence transitions when the
processor is enabled.

For an independent UWB tracking area, set `kafka.collisionProviderIDs` to
the site's provider IDs. The chart starts one Collision Processor and gives
it the enriched-location topic, state topic and transition topic. For a
shared Kafka cluster, provision a separate Hub topic set for each independent
site and grant the chart's processor credentials access to that set. The gateway
subscribes to collision transitions when provider IDs are configured.

## Disposable clusters

`HUB_DISPOSABLE_STACK=true` allows initial testing with a release candidate,
a tagged image, the chart's single-node stateful values and explicitly
enabled local-only networking options. Keep these settings confined to a
separate Kubernetes context and namespace. The migration and Helm smoke
test check database binding and API health. Run the
[airport functional profile](../../connectors/replay/benchmarks/opensky-germany-2026-04-08/README.md#functional-profile)
for end-to-end verification.


### FORMATION event reader

With the managed Kafka chart, set `kafka.formationProjectorGroup` to the exact
consumer group configured on the FORMATION projector. The chart provisions an
additional `<release>-formation-projector` KafkaUser with read access to the
motion estimates, fence transitions, and that group. Use the generated SCRAM
credential and the broker CA with the Kafka client's `read_committed` isolation.
Leave the setting empty for deployments without this reader.
See the [Kafka event contract](../../specifications/events/README.md) for wire
types, topic keys, headers and the order and identity requirements.


### Single-broker FORMATION pilot

For a new pilot broker, use the
[FORMATION Kafka example](examples/formation-kafka-values.yaml) with the
managed Kafka chart. It selects one broker/controller, an internal TLS
listener with SCRAM credentials, and six-hour retention for event topics.
The example sets an 8 GiB limit for the ephemeral broker volume. Size the
limit and the node's available disk against measured ingress and the replay
window before rollout.

The broker uses a pod-local `emptyDir`. Pod replacement discards Kafka
records, consumer offsets and compacted checkpoints. After replacement,
verify topic provisioning and establish a new source epoch before resuming
FORMATION projection. Keep the retained outbox and OpenSearch on their
own storage. Use a new release for the ephemeral pilot because Strimzi
treats a Kafka node pool's storage type as immutable.
