# OMLOX V2 Proximities Payload

## Intent
Payload for proximity-only systems (e.g., RFID, iBeacon) that do not provide full coordinates.

Spec references:
- Section 6.7.12 (`Proximity`)
- Chapter 7.13 (Processing proximity information)

## Schema (`Proximity`)

Required:
- `source`
- `provider_type`
- `provider_id`

Optional:
- `timestamp_generated`, `timestamp_sent`
- `accuracy`
- `properties`

## Ingestion endpoints

- `PUT /v2/providers/proximities` (REST)
- WebSocket topic `proximity_updates` via `/v2/ws/socket`
- MQTT optional: `/omlox/json/proximity_updates/{source}/{provider_id}`

## Processing behavior

- Hub MUST map proximity data to a zone and derive `Location` for normal processing.
- Zone type validation MUST ensure proximity zone types (RFID/iBeacon).
- Kafka ingress resolves each observation to a configured zone by its ID or
  foreign ID. The WGS84 location inherits the zone's position and floor.
- A configured minimum confidence applies before the Hub commits the batch.
  The zone can override the default via `properties.proximity_resolution`.
- One Kafka observation record carries the original proximity and the
  resolved location. The gateway publishes both from committed records.
