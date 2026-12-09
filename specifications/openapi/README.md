# OpenAPI REST contract

[The OpenAPI document](omlox-hub.v0.yaml) defines the implemented REST
contract for Open Location Hub. It covers the OMLOX `/v2` resources and
ingestion endpoints, plus the REST endpoints for the RPC extension.

Use the [OMLOX WebSocket](../omlox/websocket.md) and
[MQTT](../omlox/mqtt.md) notes for live protocol behavior. The
[Kafka event contract](../events/README.md) defines committed streams for
consumers. The [OpenAPI gap notes](omlox-openapi-gap-handling.md) cover
differences between the OMLOX PDFs, OpenAPI 3.1 and the Go generator.
