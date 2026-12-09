# Connectors

Cradle-to-grave tracking can follow the same asset from indoor UWB coverage
to outdoor GPS. A connector maps the tracking technology available at each
location to OMLOX observations. Keep the trackable ID stable across sources
so the Hub can select among their observations.

Connectors run independently of the Hub. Use REST to register providers,
trackables and geometry. Publish observations through
[WebSocket](../docs/connectors-websocket.md) or
[MQTT](../docs/connectors-mqtt.md). The gateway validates input and commits
accepted batches to Kafka. Hub processors derive motion and transitions for
live delivery and [downstream Kafka consumers](../specifications/events/README.md).

Start the gateway and processors with the [local setup](../local-hub/README.md)
before running a connector.

Keep connector configuration in the environment and document the upstream
source and its limits. Keep metadata setup with the connector when both use
the same upstream source.

| Connector | What it provides |
| --- | --- |
| [GTFS-RT](gtfs/README.md) | Vehicle positions over WebSocket or MQTT, plus station fence setup |
| [OpenSky](opensky/README.md) | Aircraft positions over WebSocket and airport-sector fences |
| [Replay](replay/README.md) | Recorded NDJSON traces with configurable pacing and synthetic interpolation |
| [UWB simulator](uwb_sim/README.md) | Moving trackables and georeferenced floorplans for a three-floor building |
