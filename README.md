# Open Location Hub

The protocol baseline is the OMLOX Hub specification version 2.0.0 (August 2023).

Open Location Hub is an OpenAPI-first Go implementation of an OMLOX-ready location hub. It provides OMLOX `/v2` REST resources, OMLOX companion MQTT and WebSocket surfaces, and hub-mediated RPC control-plane support for location-driven integrations.

The hub is vendor-neutral and environment-driven. It runs with Kafka, PostgreSQL, MQTT and JWT-based access control, and it follows a contract-first workflow with the normative REST contract in [specifications/openapi/omlox-hub.v0.yaml](specifications/openapi/omlox-hub.v0.yaml).

Key capabilities:
- OMLOX `/v2` REST resources and ingestion endpoints
- OMLOX WebSocket companion surface
- OMLOX MQTT companion surface
- OMLOX RPC control-plane support through the hub
- companion `olh` CLI for REST, WebSocket, and RPC operations
- JWT auth modes: `oidc`, `static`, and `hybrid`
- RBAC and ownership-aware authorization
- Local Kafka stack with PostgreSQL, Mosquitto and Dex
- Local starter stack with Perses and Prometheus dashboards
- Kubernetes deployment with existing or managed PostgreSQL and Kafka. [Deployment guide](deploy/kubernetes/README.md)
- `just` workflows for bootstrap, code generation, validation, and compose operations
- Unit tests and Testcontainers-based integration coverage
- Connector demonstrators under [`connectors/`](connectors)

## Omlox

This project is an independent implementation. It is not affiliated with or certified by PROFIBUS Nutzerorganisation e.V. or PROFIBUS & PROFINET International unless stated otherwise. `omlox` is a trademark of PROFIBUS Nutzerorganisation e.V. The official omlox specifications remain subject to PI/PNO license terms.

## Quickstart

Follow the [local Kafka setup](local-hub/README.md) to start the gateway,
location processors and geofence processing. The
[getting started guide](docs/getting-started.md) covers client access.

## Build Dependencies

The hub uses native CRS transformation support via PROJ, so local builds need Go 1.27.1 or newer and PROJ development libraries.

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
