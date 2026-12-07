# Getting started

Start the [local Kafka stack](../local-hub/README.md) to run the Hub gateway,
Kafka, PostgreSQL, Mosquitto and Dex. The same guide starts the location and
geofence processors and shows how to enable collisions for a tracking area.
Use the [Kubernetes guide](../deploy/kubernetes/README.md) for deployment.

Check the gateway and fetch a token from Dex.

```bash
curl -fsS http://localhost:8080/healthz
local-hub/fetch_demo_token.sh .env.example
```

## Command Line Client

The companion CLI lives in
[`Open-Location-Stack/open-location-hub-cli`](https://github.com/Open-Location-Stack/open-location-hub-cli)
and installs as `olh`.

Install it with Homebrew:

```bash
brew tap jillesvangurp/tap
brew install jillesvangurp/tap/open-location-hub-cli
```

For the local Dex fixture:

```bash
olh login \
  --hub-endpoint http://localhost:8080 \
  --token-endpoint http://localhost:5556/dex/token \
  --client-id open-location-cli \
  --client-secret cli-secret \
  --oauth-username admin@example.com \
  --oauth-password testpass123
```

The CLI covers resource CRUD, ingest helpers, WebSocket streams, and RPC calls.

## Try a connector

- [GTFS transit ingest](../connectors/gtfs/README.md)
- [OpenSky aircraft ingest](../connectors/opensky/README.md)
- [Replay captured locations](../connectors/replay/README.md)
- [Connector guide](connectors.md)
