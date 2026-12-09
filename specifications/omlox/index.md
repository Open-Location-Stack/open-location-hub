# OMLOX Hub v2 specification notes

These notes summarize the OMLOX Hub API and behavior specification
version **2.0.0 (August 2023)**, published as
`omlox-hub-spec_20112_V200_Aug23.pdf`. The
[OpenAPI document](../openapi/omlox-hub.v0.yaml) defines the Hub's REST
contract. See the [Kafka event contract](../events/README.md) for committed
motion and geofence streams.

## Scope

The official specification defines these API groups:
- Zone API
- Trackable API
- Location Provider API
- Fence API
- WebSocket publish/subscribe API
- MQTT extension (optional)
- RPC extension (optional)

Base path examples in the specification use `/v2/...`.

## Important note on completeness

The PDF explicitly states that it is accompanied by an **OpenAPI specification file** and refers to that file for the full endpoint/schema list.
This markdown captures the normative API behavior and endpoint shapes directly visible in the official PDF text and marks inferred CRUD patterns where the PDF references resource lifecycle but does not print every method/path variant inline.

The [source comparison](source-comparison.md) records how the PDF compares
with the upstream Git and OpenAPI versions, including precedence decisions.

## Files

- [Zones](zones.md)
- [Trackables](trackables.md)
- [Location providers](location-providers.md)
- [Fences](fences.md)
- [Locations](locations.md)
- [Proximities](proximities.md)
- [WebSocket](websocket.md)
- [MQTT](mqtt.md) and [MQTT extension](mqtt-extension.md)
- [RPC extension](rpc-extension.md)
- [Metadata sync extension](metadata-sync-extension.md)
- [Flowcate reference extensions](flowcate-reference-extensions.md)
