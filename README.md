# Open Location Hub

Open Location Hub is cloud-native tracking middleware for operations that span
devices, sites and regions. The goal is cradle-to-grave tracking of absolutely
everything, everywhere, at any time, with whatever tracking technology is at
your disposal. Coverage and update frequency depend on the observations the
connected providers can supply.

Providers plug in through OMLOX or a connector. Applications consume the
same event contract as tracking technologies and sites change.

A warehouse can feed local UWB coordinates to the Hub while its fleet supplies
GPS positions. The Hub produces live positions, motion estimates, and events
such as entry into a warehouse zone. Applications can use the same event
contract for both feeds and keep their own maps, history, and business rules.

The Hub is written in Go and implements the OMLOX Hub 2.0.0 protocol baseline
(August 2023). The gateway validates and authorizes REST, MQTT, and WebSocket
traffic. Kafka carries committed observations to workers that estimate
motion and evaluate spatial rules. PostgreSQL holds the Hub catalog and
workspace ownership. The companion `olh` CLI exercises REST and WebSocket
operations and the Hub-mediated RPC control plane. The
[OpenAPI contract](specifications/openapi/omlox-hub.v0.yaml) defines REST behavior.

Run the same processing stages on one server for a local integration or
replicate gateway and worker workloads independently on Kubernetes. Motion
and geofencing scale across trackable partitions. Optional collision
processing assigns a tracking area to one owner so the same contact does not
run on two workers. See the [runtime architecture](docs/architecture.md) and
[scaling design](engineering/spatial-streaming-plan.md) for sizing and ordering.

- [Integrate a provider](docs/connectors.md) with REST, MQTT, or WebSocket, or
  try the examples under [`connectors/`](connectors).
- [Consume events](specifications/events/README.md) from committed Kafka
  topics for application projections or use the live MQTT and WebSocket APIs.
- [Configure access](docs/auth.md) with OIDC, static JWT keys, or hybrid mode
  and scope roles to workspace-owned resources.
- [Deploy on Kubernetes](deploy/kubernetes/README.md) with managed or existing
  PostgreSQL and Kafka. [Monitor the Hub](deploy/observability/README.md) with
  OpenTelemetry, Prometheus, and Perses.

## OMLOX

This project is an independent implementation. It is not affiliated with or certified by PROFIBUS Nutzerorganisation e.V. or PROFIBUS & PROFINET International unless stated otherwise. `omlox` is a trademark of PROFIBUS Nutzerorganisation e.V. The official omlox specifications remain subject to PI/PNO license terms.

## Quickstart

Follow the [local Kafka setup](local-hub/README.md) to start the gateway,
location processors and geofence processing. The
[getting started guide](docs/getting-started.md) covers client access.

The local stack supplies PostgreSQL, Kafka, Mosquitto, and Dex. Use the `just`
workflows below for build, generation and validation. The repository includes
unit tests and Docker-backed integration tests.

## Build Dependencies

The hub uses native CRS transformation support via PROJ, so local builds need Go 1.27.4 or newer and PROJ development libraries.

macOS with Homebrew:
- `brew install just pkgconf proj protobuf`
- the repository `just` workflows use the repo-local `tools/bin/pkg-config` shim when `pkg-config` is not available on the shell path

Debian/Ubuntu:
- `sudo apt-get update`
- `sudo apt-get install -y golang-go just build-essential pkg-config libproj-dev proj-data protobuf-compiler`

Notes:
- `just bootstrap` installs the pinned Go code generators and analysis tools used by this repository
- Python demos use Python 3.14.7 (selected by `.python-version`) and `uv`; `just check-python` validates their locked environments
- Docker builds install the required PROJ packages inside the image
- Linux and Docker workflows are the validated CRS execution paths in this repository
- direct `go test` and `go build` invocations use `PKG_CONFIG="$PWD/tools/bin/pkg-config"` when `pkg-config` is not globally available
- the repo-local `tools/bin/pkg-config` shim emits a one-time warning on macOS when it is used

## Key Commands
- `just lint` runs `go vet`, `staticcheck`, `govulncheck`, `go mod tidy`, and generated-file cleanliness checks
- `just test-race` runs the Go race detector across the repository's testable packages
- `just check` runs formatting, lint, tests, and build
- `just test-int` runs integration tests with Docker

## CLI

The companion CLI lives in
[`Open-Location-Stack/open-location-hub-cli`](https://github.com/Open-Location-Stack/open-location-hub-cli).
It installs as `olh` and covers hub login, CRUD for zones, trackables,
providers, and fences, location/proximity ingest, WebSocket streams, and RPC
calls.

Install it with Homebrew:

```bash
brew tap jillesvangurp/tap
brew install jillesvangurp/tap/open-location-hub-cli
```

With the local Dex fixture, `olh login` stores the hub and OAuth settings used
by subsequent commands:

```bash
olh login \
  --hub-endpoint http://localhost:8080 \
  --token-endpoint http://localhost:5556/dex/token \
  --client-id open-location-cli \
  --client-secret cli-secret \
  --oauth-username admin@example.com \
  --oauth-password testpass123
```

Common checks:

```bash
olh zones list
olh locations stream
olh rpc available
```

## Deployment

The [Kubernetes guide](deploy/kubernetes/README.md) covers the Hub workloads,
image reference, and PostgreSQL and Kafka provisioning. The
[configuration reference](docs/configuration.md) lists the runtime settings.

## Software Docs
- [docs/getting-started.md](docs/getting-started.md)
- [docs/index.md](docs/index.md)
- [docs/architecture.md](docs/architecture.md)
- [docs/configuration.md](docs/configuration.md)
- [docs/auth.md](docs/auth.md)
- [docs/rpc.md](docs/rpc.md)
- [docs/connectors.md](docs/connectors.md)
- [OMLOX integration behavior](docs/omlox-0.2-integration-compatibility.md)
- [docs/connectors-websocket.md](docs/connectors-websocket.md)
- [docs/connectors-mqtt.md](docs/connectors-mqtt.md)

## Connector Demonstrators
- [connectors/README.md](connectors/README.md)
- [local-hub/README.md](local-hub/README.md)
- [connectors/gtfs/README.md](connectors/gtfs/README.md)
- [connectors/opensky/README.md](connectors/opensky/README.md)
- [connectors/replay/README.md](connectors/replay/README.md)

## Utility Scripts
- [scripts/log_locations.py](scripts/log_locations.py)
- [scripts/log_fence_events.py](scripts/log_fence_events.py)
- [scripts/log_collision_events.py](scripts/log_collision_events.py)
- [scripts/check_fence_alignment.py](scripts/check_fence_alignment.py)

## Companion Projects
- [Open Location Hub CLI](https://github.com/Open-Location-Stack/open-location-hub-cli)

## Engineering Docs
- [engineering/index.md](engineering/index.md)
- [engineering/testing.md](engineering/testing.md)
- [engineering/openapi-governance.md](engineering/openapi-governance.md)
