# Local Kafka stack

Run these commands from the repository root with Docker Compose, `just` and
the `goose` CLI installed. `just bootstrap` installs the repository's pinned
Goose version. The stack starts the Hub gateway, PostgreSQL, Kafka,
Mosquitto and Dex.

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

```bash
curl -fsS --retry 20 --retry-connrefused http://localhost:8080/healthz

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
- For load and recovery checks, use the
  [airport functional profile](../connectors/replay/benchmarks/opensky-germany-2026-04-08/README.md#functional-profile).
