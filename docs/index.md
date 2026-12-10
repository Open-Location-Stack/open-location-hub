# Software Documentation

Open Location Hub is cloud-native tracking middleware. The goal is
cradle-to-grave tracking of absolutely everything, everywhere, at any time,
with whatever tracking technology is at your disposal. The Hub turns the
observations that connected providers can supply into positions, motion
estimates and spatial events. See the [runtime architecture](architecture.md)
for the responsibilities of the Hub, the provider, and the consuming application.

- [Start a local Hub and connect the CLI](getting-started.md)
- [Read the runtime architecture and integration boundaries](architecture.md)
- [Configure a Kubernetes installation](../deploy/kubernetes/README.md)

The companion command line client is
[`Open-Location-Stack/open-location-hub-cli`](https://github.com/Open-Location-Stack/open-location-hub-cli).
It installs as `olh` and covers local login, resource CRUD, ingest helpers,
WebSocket streams, and RPC calls.

Homebrew install:

```bash
brew tap jillesvangurp/tap
brew install jillesvangurp/tap/open-location-hub-cli
```

## Runtime and service contracts

- [Configuration reference](configuration.md)
- [Authentication and authorization](auth.md)
- [Workspace ownership and provider isolation](provider-isolation.md)
- [RPC control plane](rpc.md)
- [OMLOX integration behavior](omlox-0.2-integration-compatibility.md)
- [Kafka motion and geofence event contract](../specifications/events/README.md)
- [Monitoring, lag and replay dashboards](../deploy/observability/README.md)

## Connectors

- [`docs/connectors.md`](connectors.md)
- [`docs/connectors-websocket.md`](connectors-websocket.md)
- [`docs/connectors-mqtt.md`](connectors-mqtt.md)

Connector demonstrators live outside the hub runtime under
[`connectors/`](../connectors).
Shared connector-agnostic utility scripts live under
[`scripts/`](../scripts).
The shared local runtime is documented in
[`local-hub/README.md`](../local-hub/README.md).
Connector examples include
[`connectors/gtfs/README.md`](../connectors/gtfs/README.md)
and
[`connectors/opensky/README.md`](../connectors/opensky/README.md),
plus
[`connectors/replay/README.md`](../connectors/replay/README.md).
