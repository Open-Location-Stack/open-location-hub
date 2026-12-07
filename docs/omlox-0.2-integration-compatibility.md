# OMLOX integration behavior

The Hub implements the published August 2023 OMLOX Hub 2.0.0 wire
interfaces. Use the [REST contract](../specifications/openapi/omlox-hub.v0.yaml)
and the [MQTT](../specifications/omlox/mqtt.md) and
[WebSocket](../specifications/omlox/websocket.md) companion specifications.

| Integration | Behavior |
| --- | --- |
| REST ingestion | `PUT /v2/providers/locations` and `PUT /v2/providers/proximities` return 204 after the Kafka transaction commits. A 204 response has no body. |
| Resource reads | Resource lists return IDs. Use `/summary` for full objects. Zone, provider, fence and sensor PUT operations return 204. Trackable PUT returns the updated representation. |
| Projection | REST location and fence reads default to EPSG:4326. Request the source or target CRS explicitly for local comparisons. Ground control points use alternating `[longitude, latitude]` and `[x, y]` arrays with at least four mappings. |
| WebSocket | Connect to `/v2/ws/socket`. Location and motion subscriptions default to EPSG:4326. Use `crs=local` for native coordinates. Preserve provider IDs, timestamps, CRS and source when forwarding an observation. |
| MQTT | Use an MQTT 5 broker. Retained RPC announcements expire after 120 seconds. Broker acknowledgement confirms MQTT receipt. |
| Motion and rules | The Ingress Location Processor emits one input per associated trackable. The Location Kalman Filter Processor produces motion on an asset's partition. Fence events follow trackable estimates. Collision events require a configured tracking area and gateway topic. |

A provider location and the corresponding trackable motion describe different
pipeline stages. When a bridge subscribes to both, choose the source stream that
matches the integration and keep its identity and payload intact. Local
recordings can validate translation, projection and event delivery. Record the
source product and version, subscription parameters, Hub and CLI revisions and
fixture when reporting interoperability results.
