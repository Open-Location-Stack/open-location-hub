# OMLOX V2 Trackable API

## Intent
Management and behavior of trackable entities that aggregate one or more location providers.

Spec references:
- Chapter 6.3 (Trackable API)
- Chapter 9 (Trackables)
- Section 6.7.13 (`Trackable`)

## Resource Schema (`Trackable`)

Key fields from section 6.7.13:
- `id` (UUID, required)
- `type` (required): `omlox` | `virtual`
- `name` (string)
- `geometry` (Polygon)
- `extrusion` (number)
- `radius` (number, meters; per-trackable override for collision and fallback geometry extent)
- `location_providers` (list of provider IDs)
- geofencing/collision parameters:
  - `fence_timeout`
  - `exit_tolerance`
  - `tolerance_timeout`
  - `exit_delay`
- `locating_rules` (list)
- `properties` (object)

## Operations

### Inferred resource lifecycle operations
Trackable API is defined as a management API. The companion OpenAPI surface used in this repository now includes:
- `/v2/trackables`
- `/v2/trackables/summary`
- `/v2/trackables/motions`
- `/v2/trackables/{trackableId}`
- `/v2/trackables/{trackableId}/fences`
- `/v2/trackables/{trackableId}/location`
- `/v2/trackables/{trackableId}/locations`
- `/v2/trackables/{trackableId}/motion`
- `/v2/trackables/{trackableId}/providers`
- `/v2/trackables/{trackableId}/sensors`

Current repository contract status:
- CRUD, summary, motion, nested read endpoints, and collection delete are implemented.

## Behavioral requirements

- A trackable location is based on updates from assigned location providers.
- `omlox` type supports self-assignment style, `virtual` type supports API assignment.
- Trackable/fence interaction and collision behavior is normative in chapters 9, 10, and 11.

Current repository behavior:
- If an incoming `Location` already names `trackables`, the hub uses that explicit association.
- If `trackables` is omitted, all trackables assigning the incoming provider are associated with the observation. Each trackable independently applies its locating rules. No match leaves the location unassociated.
- An operator can enable explicit trackable addressing for a provider that multiplexes independent assets. This Hub policy requires one already assigned canonical trackable UUID per location and rejects proximity payloads for that provider. A violation rejects the entire observation batch through REST, MQTT, or WebSocket. See [explicit trackable addressing](../../docs/configuration.md#explicit-trackable-addressing).
- `locating_rules` select among a trackable's provider/source candidates. The highest
  matching priority wins; unmatched candidates have priority zero. Equal priorities
  use the newest generated timestamp and preserve the existing selection on an
  exact tie. With no rules, only a strictly newer generated timestamp is significant.
- All retained candidates are re-evaluated on each associated update. An older
  observation cannot replace a newer candidate from the same provider and source
  for that trackable. Different trackables can retain different observations from
  the same provider and source.
- Expressions support comparisons (`=`, `!=`, `<`, `<=`, `>`, `>=`), `AND`,
  parentheses, boolean literals, numeric values, and quoted strings. Properties
  are `accuracy`, `name` (provider name), `type` (provider technology), `source`,
  `provider_id`, `floor`, `speed`, and `timestamp_diff` (generated-time age in ms).
  Missing comparison operands do not match. Omitted floor uses zero.
- Rule parsing and operand type validation happen before persisting trackables.
  Expressions are limited to 4096 bytes and 64 nested groups.
- Provider location streams remain independent of the selected trackable location.
  The trackable `/locations` route returns the latest associated observations
  per provider and source.
  Motion read endpoints work with collision processing disabled.
- The Location Kalman Filter Processor owns the trackable's estimates and
  filter state. A source/frame switch or a backwards selected event time
  resets the filter. With revision-aware selection enabled, metadata changes
  take effect for an asset on its next input.
- The REST `force_location_update` parameter reprocesses gateway projections
  from retained observations for the trackable. With Kafka ingestion, the
  gateway does not append another observation or evaluate fence and collision
  transitions during this operation.

## Circular extent and collisions

`radius` defaults to zero and is used for both fence and collision decisions. When
set, motion geometry is a 64-segment approximation of the circle around the selected
position. Arbitrary supplied polygon bounding boxes do not determine collisions.

The Collision Processor evaluates estimates from configured providers in a
tracking area. Each significant intersecting update emits
`collision_start` or `colliding`. The trackable updated last is first in the pair.
Active pairs are considered even after a move outside the spatial search window.
Table 14 controls separation: provider values override each trackable's values,
exit tolerances add, and timeout values use the maximum of the two sides (infinity
wins). The minimum active separation deadline emits `collision_end` without another
position update. Sample expiry in the Collision Processor also ends active contacts.

Explicit floors must match. With known z-coordinates and explicit extrusions,
vertical intervals must intersect; zero extrusion is a plane. Missing extrusion is
unbounded within the applicable floor, following the companion JSON description.
Missing location height leaves the horizontal/floor comparison. Mixed elevation
references are excluded from comparisons because section 7.14 leaves them undefined.

Collision candidates use an Earth-centered spatial index to avoid geographic date
line and polar projection discontinuities. Final horizontal distance and geometry
use a short-range planar approximation in meters. The emitted collision area is a
point for tangency and a polygonal approximation of the intersection boundary
otherwise. That closed boundary is encoded as a `LineString`, following the
`collision_area` schema in section 6.7.2 and the companion JSON, even though the
behavioral chapter describes the overlap as an area.
