# Run Open Location Hub locally

Run these commands from the repository root with Docker Compose, `just` and
the `goose` CLI installed. `just bootstrap` installs the repository's pinned
Goose version. Start the gateway and its dependencies first, then start the
processors.

The gateway serves REST, WebSocket and MQTT. It commits observations to
Kafka and reads committed results for live delivery. PostgreSQL holds the
Hub's identity and configuration. Mosquitto provides local MQTT access
and Dex issues development tokens.

## Start the gateway

Keep an existing `.env` when restarting this stack. The examples below use
the local PostgreSQL connection and credentials from `.env.example`.

```bash
test -f .env || cp .env.example .env
docker compose --env-file .env.example up -d --wait postgres
POSTGRES_URL='postgres://postgres:postgres@localhost:5432/openrtls?sslmode=disable' just migrate-up

export KAFKA_GATEWAY_FENCE_TOPIC=location-hub.fence-transitions.v1
just compose-shadow-up
```

Set `KAFKA_COLLISION_PROVIDER_IDS` to a comma-separated list of providers and
`KAFKA_GATEWAY_COLLISION_TOPIC=location-hub.collision-transitions.v1` before
starting the gateway if you want to test collision events. Use one configured
tracking area. For local metrics, start with `just compose-shadow-monitoring-up`
and use the [monitoring guide](../deploy/observability/README.md).

## Start processing

Run these commands in the same shell after the gateway is healthy. The
gateway creates its persisted Hub identity on first startup. The processors
use that identity and the Compose-network address of PostgreSQL.

| Process | Role |
| --- | --- |
| Configuration relay | Publishes committed PostgreSQL configuration revisions to Kafka |
| Ingress Location Processor | Routes observations to the partition for each associated trackable |
| Location Kalman Filter Processor | Selects inputs and produces motion estimates |
| Geofence Processor | Uses motion and fence geometry to produce entries and exits |
| Collision Processor, optional | Evaluates contacts for one tracking area |

```bash
curl -fsS --retry 20 --retry-connrefused http://localhost:8080/readyz

hub_compose() {
  docker compose --env-file .env.example -f docker-compose.yml \
    -f deploy/kafka/compose.shadow.yaml "$@"
}

export HUB_ID="$(hub_compose exec -T postgres psql -U postgres -d openrtls \
  -Atc 'SELECT hub_id FROM hub_metadata')"
export HUB_CONFIG_READ_URL='postgres://postgres:postgres@postgres:5432/openrtls?sslmode=disable'

hub_compose run -d --no-deps -e HUB_ID app config-relay
hub_compose run -d --no-deps -e HUB_ID app ingress-location-processor
hub_compose run -d --no-deps -e HUB_ID app location-kalman-filter-processor
hub_compose run -d --no-deps -e HUB_ID app geofence-processor
```

If you configured collision providers, also run
`hub_compose run -d --no-deps -e HUB_ID app collision-processor`. When using
monitoring, add `-f deploy/observability/compose.hub.yaml` to `hub_compose`
so the gateway and each processor export metrics to the same Collector.
Use `hub_compose ps -a` to find the processor containers and stop them with
`docker stop`. Run `hub_compose stop` to stop the services while keeping their
containers and volumes for reuse.

## Connect

- API and health check at `http://localhost:8080`
- WebSocket at `ws://localhost:8080/v2/ws/socket`
- MQTT at `tcp://localhost:1883`
- Dex uses the local accounts `admin@example.com`, `reader@example.com`
  and `owner@example.com` with the fixture password `testpass123`.
- Fetch an administrator token with
  `local-hub/fetch_demo_token.sh .env.example`. The script returns JSON
  containing `access_token`.
- Use the [connector examples](../connectors/README.md) to feed the Hub,
  or use the [Kafka event contract](../specifications/events/README.md)
  to consume committed motion and transitions.
- Check `/healthz` for liveness and `/readyz` for dependency readiness.
  Use the [monitoring guide](../deploy/observability/README.md) for lag,
  checkpoint recovery and delivery drops.
- For load and recovery checks, use the
  [airport functional profile](../connectors/replay/benchmarks/opensky-germany-2026-04-08/README.md#functional-profile).

## Local FORMATION integration

Use Docker Compose 2.24.4 or newer for the override syntax. Run
`just bootstrap` once for the pinned migration tool. On a workstation with
the local FormationMap k3d cluster on Colima, start the dedicated Hub stack
and connect it to the cluster.

```bash
export DOCKER_CONTEXT=colima
just formation-local up-k3d
just formation-local ps
```

Use `just formation-local up` for a standalone Compose run. The gateway is
available on the host at `http://127.0.0.1:18081` and listens for WebSocket
subscriptions at `ws://127.0.0.1:18081/v2/ws/socket`. The k3d profile adds
`http://spatial-hub.formationmap.svc.cluster.local:8080` and Kafka bootstrap
`spatial-kafka.formationmap.svc.cluster.local:9094` for cluster workloads.
The k3d command updates both service endpoints when Compose recreates the
containers. When the FormationMap local gateway includes the Hub route,
use `https://hub.localhost.formationmap.com` on the workstation and
`wss://hub.localhost.formationmap.com/v2/ws/socket` for
subscriptions. Trust the local Caddy CA for those endpoints. Use local
development credentials.

This profile runs one private Kafka broker with a 512 MiB temporary filesystem
and six-hour retention on event topics. Compose restarts the Hub gateway and
processors unless stopped explicitly. The processors also reconnect internally
after transient Kafka failures and resume from their committed offsets. Hub
PostgreSQL uses a separate local volume. `just formation-local stop` discards
Kafka data, offsets and checkpoints.
Run the same startup command again to provision the broker and reconnect the
local services. Current FORMATION API and Agent deployments need integration
configuration and code to use those endpoints.

Run `just formation-local outbox-topics` to provision the three FORMATION
v1 output topics after starting the private broker. The command prints each
topic ID for the API outbox configuration. Each topic has 16 partitions, one
replica, and six-hour retention by default. `FORMATION_OUTBOX_RETENTION_MS`
sets retention when provisioning a new broker. The command validates existing
topics and leaves their settings in place. After broker replacement, reconcile
the retained API outbox window before using the new topic IDs.

Run the Alder Pump Works Hub fixture with `uv` and `jq` installed.

```bash
HUB_TOKEN="$(just formation-local token | jq -er .access_token)" \
  uv run --locked --project connectors/uwb_sim \
  python connectors/uwb_sim/formation_factory_smoke.py
```

The fixture upserts two factories, three Hub floor frames, four UWB movers
and two GPS trucks. It requests a Kafka commit acknowledgement on every
location batch, observes WGS84 motion, checks exact fence entries and exits
through a lift floor change, and moves a fence before replaying the tugs.
The test edits Hub fixtures through its REST API. For the in-app Simulator,
floor-plan editing, Agent sync, FORMATION projection and Insights, use the
[Alder Pump Works acceptance checks](https://github.com/formation-res/tasks-and-issues/blob/main/tasks/open-location-hub-formation-integration/build-two-factory-tracking-demo.md).
