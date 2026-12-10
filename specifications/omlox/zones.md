# OMLOX V2 Zone API

## Intent
Zone setup and spatial transformation context for location processing.

Spec references:
- Chapter 6.2 (Zone API)
- Chapter 7 (Zone behavior)
- Chapter 7.12 (zone announcement)

## Resource Schema (`Zone`)

Key fields from section 6.7.19:
- `id` (UUID, required)
- `type` (string, required)
- `foreign_id` (string)
- `position` (Point, optional)
- `radius` (number, proximity zone radius)
- `ground_control_points` (list; required for non-proximity complete configs)
- `incomplete_configuration` (boolean)
- `measurement_timestamp` (date)
- `site`, `building`, `floor`, `name`, `description`, `address`
- `wgs84_height` (number)
- `properties` (object)

## Operations

### `GET /v2/zones/{zoneId}`
Explicitly shown in chapter 7.12 as example lookup for zone existence.

### `POST /v2/zones`
Used for both:
- uninitialized zone announcement (`incomplete_configuration=true`)
- initialized zone announcement (complete required fields)

### Inferred resource lifecycle operations
The Zone API is defined as setup/management API. The companion OpenAPI surface used in this repository now includes:
- `/v2/zones`
- `/v2/zones/summary`
- `/v2/zones/{zoneId}`
- `/v2/zones/{zoneId}/transform`
- `/v2/zones/{zoneId}/createfence`

Current repository contract status:
- CRUD, summary, transform, collection delete, and fence derivation routes are implemented.

## Behavioral requirements

- Zone id MUST be stable for a localization system.
- Hub MUST support zone types including `uwb`, `wifi`, `rfid`, `ibeacon`.
- For non-proximity zones, GCP mapping is required for complete config.
- Hub MUST support CRS handling for EPSG:4326, UTM/UPS projections listed in chapter 7.
- Uninitialized zones are normative and MUST be supported.

## Hub Extension: `properties.proximity_resolution`

For RFID and iBeacon zones, `properties.proximity_resolution.entry_confidence_min`
overrides the Hub's minimum accepted confidence. Supply a nonnegative number.
When the threshold is positive, a proximity observation must include a
confidence value that meets it. The resolved location uses the zone's
configured position and floor.

Nonempty zone `foreign_id` values are unique within each workspace and within
the separate namespace for unowned legacy zones. A dedicated Hub using
unowned zones retains the uniqueness in OMLOX section 7.7. Migration 00007
enforces both namespaces in PostgreSQL, and zone UUIDs remain globally unique.
Resolve any reused aliases before rolling back to global alias uniqueness.
Complete proximity zone positions use longitude/latitude and their radius must
be nonnegative.
