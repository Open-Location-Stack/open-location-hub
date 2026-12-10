# OMLOX V2 Locations Payload

## Intent
Canonical payload for location updates consumed by the hub.

Spec references:
- Section 6.7.8 (`Location`)
- Chapter 7.3 (Processing location updates from a zone)
- Chapter 7.8 (processing flow)

## Schema (`Location`)

Required:
- `position` (Point)
- `source` (zone id or foreign id)
- `provider_type`
- `provider_id`

Optional (selected):
- `trackables` (list)
- `timestamp_generated`, `timestamp_sent` (ISO-8601 UTC)
- `crs` (`local` or supported EPSG)
- `accuracy`, `floor`, `speed`, `course`
- `associated`, heading fields
- `elevation_ref` (`floor` | `wgs84`)
- `properties` (object)

## Ingestion endpoints

- `PUT /v2/providers/locations` (REST)
- WebSocket topic `location_updates` via `/v2/ws/socket`
- MQTT optional: `/omlox/json/location_updates/pub/{provider_id}`

## Response/processing behavior

- Hub MUST process updates according to chapter 7 flow.
- Hub MUST publish resulting updates to WebSocket subscribers immediately.
- Current repository behavior accepts omitted `crs`, `local`, and named EPSG codes.
- In MQTT extension, the hub publishes derived local and WGS84 variants when the necessary transformation is available.
- Local georeferencing is derived from `Zone.ground_control_points`; named CRS conversion is delegated to the runtime projection engine.
- If a requested derived variant cannot be produced safely, the hub suppresses that variant rather than publishing incorrect coordinates.
- The gateway stores the validated batch in Kafka before confirming acceptance. Provider location updates come from committed observations.
- The Location Kalman Filter Processor emits separate trackable motion estimates. Continuing estimates can carry `course` and `speed` in the OMLOX location payload.


Omitted `timestamp_generated` is set to hub UTC time. Omitted `floor` inherits
from the source zone, or defaults to zero. Omitted `crs` means `local`, and omitted
`elevation_ref` means `floor`. A workspace caller's local input must reference
a zone UUID or exact `foreign_id` in the bound workspace. Unscoped input can use
an exact zone UUID or an unowned zone's `foreign_id`. When both match, the UUID
takes precedence. The Hub rejects an unresolved local source. An incomplete
known zone permits native local delivery while geographic projection is unavailable.
Supported named projections are WGS84, all northern/southern UTM zones, and UPS.
