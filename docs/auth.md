# Authentication and Authorization

This project supports standards-based JWT bearer authentication for the REST API and an authorization model built around JWT claims plus a server-side permissions file.

The same token verifier is also used for the OMLOX WebSocket surface, but WebSocket authentication happens per message through `params.token` instead of the HTTP `Authorization` header.

## Modes

- `none`: disable auth checks
- `oidc`: verify bearer tokens through OIDC discovery and JWKS
- `static`: verify bearer tokens against static PEM keys or JWKS URLs
- `hybrid`: accept either OIDC-verified or static-key tokens

## OIDC and JWKS

The Hub starts without contacting the identity provider or remote key server.
In `oidc` mode, the first token verification loads metadata for `AUTH_ISSUER`
and fetches the published signing keys. `static` mode fetches any configured
remote JWKS URL on demand. In `hybrid` mode, the Hub tries configured PEM keys
before it attempts to load remote keys.

A request requiring a key the Hub has yet to load can wait up to
`AUTH_HTTP_TIMEOUT` for the shared fetch. The Hub rejects the token if it still
cannot verify it. Later requests can retry. A failed refresh has a five-second
retry delay. Once the Hub has a signing key, it can verify tokens with that key
while refreshing the JWKS after `AUTH_OIDC_REFRESH_TTL`. A failed refresh keeps
the last fetched keys. Token expiry, issuer, audience and signature checks
continue to apply.

Relevant settings:

- `AUTH_ISSUER`
- `AUTH_AUDIENCE`
- `AUTH_ALLOWED_ALGS`
- `AUTH_CLOCK_SKEW`
- `AUTH_HTTP_TIMEOUT`
- `AUTH_OIDC_REFRESH_TTL`

## Trusted FORMATION identities

Set `AUTH_SCOPE_BINDINGS_FILE` to opt in to an operator-managed map from each
verified JWT issuer and subject to a FORMATION workspace or Hub operator. The
Hub requires an enabled JWT mode, `AUTH_ISSUER`, and `AUTH_AUDIENCE`. Mount the
JSON file as read-only and restart the Hub when the bindings change.

```json
[
  {"issuer": "https://identity.example.com", "subject": "agent-a", "workspace_id": "workspace-a"},
  {"issuer": "https://identity.example.com", "subject": "hub-operator", "operator": true}
]
```

Every entry must use the configured issuer and an exact subject from a signed
token. Each issuer and subject pair may appear once. A workspace identity's
provider ID is its workspace ID. Hub operators require an explicit entry and
the same operation permissions as other identities. The Hub rejects a missing,
empty, or invalid bindings file during startup. Leave the setting unset to
disable identity binding.

Set `geometry_revision_reader` on a dedicated Agent's workspace binding and
grant its role the exact geometry commit readback route. See
[geometry commit receipts](provider-isolation.md#geometry-commit-receipts).

REST requests and WebSocket messages use the same binding check after JWT
verification. A verified identity without a binding receives HTTP 403 or the
corresponding WebSocket authorization error. The bindings file defines the
workspace, provider, and operator scope independently of routing claims and
request bodies.

Provider metadata and current-location routes apply both route permissions
and the verified workspace binding. A tenant can create its exact provider ID.
Provider lists, summaries, sensors, and latest-location reads and deletes use
the provider row owned by that workspace. A tenant's collection delete applies
only to its provider. Operators retain installation-wide access where their
route permissions allow it.

Existing providers stay unowned after the schema upgrade. An operator must
explicitly adopt the verified provider row before the matching tenant can use
it. For a reviewed adoption, set the provider row's `workspace_id` to its exact
`id` in PostgreSQL while the row is still unowned. Provider payload properties
carry no authorization. Ownership remains recorded after the provider is
deleted.

Related-resource results and Kafka processing have separate scope checks.

A workspace-bound caller submits locations for its bound provider and names
one owned trackable assigned to that provider per observation. Proximity
payloads lack a trackable ID and receive HTTP 400. The Hub checks every
effective provider ID before looking up metadata or accepting any observation.
REST single-provider writes use the path ID, which replaces the ID in the
body. An out-of-scope provider rejects the entire write with HTTP 403 or
WebSocket error `10004`.

A workspace-bound caller creates trackables under that workspace and can
query, edit, or delete its own trackables. Lists, summaries, and derived motion
reads use that same owner. Trackable assignments can contain only the
workspace's provider. Legacy unowned trackables need explicit ownership
assignment before a scoped caller can access them.

A workspace-bound WebSocket subscription uses the verified workspace and the
access token's expiration time. The Hub rejects explicit resource filters
outside that workspace and checks ownership before projecting or queuing
events. Subscribe with a fresh token to resume live delivery after expiration.
The Hub suppresses metadata deletes with no trusted former owner. A workspace
collision subscription receives Kafka decisions stamped for that workspace
when the provider and both participants still belong to it. Explicit collision
object and projection zone filters are subject to the same ownership checks.
Topic permissions still apply.

## Authorization Model

Authorization uses a role and ownership based model:

- authenticate the bearer token first
- extract a role-like claim from the JWT via `AUTH_ROLES_CLAIM`
- load path permissions from `AUTH_PERMISSIONS_FILE`
- optionally enforce ownership checks with the claim configured by `AUTH_OWNED_RESOURCES_CLAIM`

Supported permission values:

- `CREATE_ANY`
- `READ_ANY`
- `UPDATE_ANY`
- `DELETE_ANY`
- `CREATE_OWN`
- `READ_OWN`
- `UPDATE_OWN`
- `DELETE_OWN`

Method mapping:

- `GET` and `HEAD` require `READ_*`
- `POST` requires `CREATE_*`
- `PUT` and `PATCH` require `UPDATE_*`
- `DELETE` requires `DELETE_*`

`*_OWN` permissions apply to routes that include explicit path identifiers, such as `/v2/providers/:providerId`. Collection routes such as `/v2/zones` use the corresponding `*_ANY` semantics.

## Permissions File

The permissions file is YAML. Top-level keys are values from the configured role claim. Production deployments normally use a role or group claim. The included Dex development fixture uses `email` because Dex's local password database produces deterministic user identity claims without extra role mapping. That is a development convenience, not a production recommendation.

Example:

```yaml
admin@example.com:
  description: Full access
  /v2/*:
    - CREATE_ANY
    - READ_ANY
    - UPDATE_ANY
    - DELETE_ANY
  rpc:
    discover: true
    invoke:
      "*": true

reader@example.com:
  description: Read-only access
  /v2/zones:
    - READ_ANY
  /v2/zones/:zoneId:
    - READ_ANY
  /v2/rpc/available:
    - READ_ANY
  rpc:
    discover: true
    invoke:
      com.omlox.ping: true
      com.omlox.identify: true
```

Path placeholders are used for ownership checks. The hub derives claim keys from route parameter names. For example `:providerId` maps to `provider_ids`.

RPC policy entries are evaluated after route-level authorization. They use a
dedicated `rpc` section per role:

- `discover: true` allows `GET /v2/rpc/available`
- `invoke` lists allowed method names
- `invoke` entries may be:
  - exact method names such as `com.omlox.ping`
  - prefix wildcards such as `com.vendor.*`
  - `*` for full RPC invocation access

This means a role can be allowed to reach the RPC endpoint path but still be
blocked from invoking a specific method.

A caller with a trusted workspace binding can discover and invoke the Hub's
local `com.omlox.ping` and `com.omlox.identify` diagnostics when its RPC role
allows them. MQTT-discovered handlers and `com.omlox.core.xcmd` require an
installation operator binding on a shared Hub. The same role rules still apply.

WebSocket policy entries are evaluated separately from REST route permissions. They use a dedicated `websocket` section per role:

- `subscribe` lists topic names or wildcard patterns the role may subscribe to
- `publish` lists topic names or wildcard patterns the role may send `message` events to

Example:

```yaml
admin@example.com:
  websocket:
    subscribe:
      "*": true
    publish:
      location_updates: true
      proximity_updates: true
```

The WebSocket policy matcher supports exact topic names and suffix-style wildcard patterns such as `location_*`.

Subscribe-only topics include:
- `location_updates`
- `location_updates:geojson`
- `proximity_updates`
- `trackable_motions`
- `fence_events`
- `fence_events:geojson`
- `collision_events` when collisions are enabled
- `metadata_changes` for resource create, update, and delete notifications on zones, fences, trackables, and location providers

## Ownership Claims

Ownership-aware rules use the claim configured by `AUTH_OWNED_RESOURCES_CLAIM`.

Expected shape:

```json
{
  "<owned_resources_claim>": {
    "provider_ids": ["provider-1"],
    "trackable_ids": ["trackable-1"],
    "zone_ids": ["zone-1"],
    "fence_ids": ["fence-1"],
    "source_ids": ["source-1"]
  }
}
```

For `*_OWN` permissions, the request path parameter must be present in the matching owned-resource list.

## Error Handling

- REST errors use the standard JSON envelope:

```json
{
  "type": "bad_request",
  "code": 400,
  "message": "invalid request body",
  "details": ["JSON syntax error at byte offset 18: invalid character '}' looking for beginning of object key string"]
}
```

- `401 Unauthorized`: missing bearer header, malformed token, invalid signature, bad issuer, bad audience, expired token, or other authentication failure
- `400 Bad Request`: invalid JSON, multiple JSON documents, oversized request bodies, invalid path parameters, or service validation failures; the `details` array identifies the field, parameter, byte offset, limit, or validation rule where possible
- `403 Forbidden`: authenticated token lacks a matching permission or ownership claim; REST responses include the required permission pair, the matched route rule when one exists, and ownership claim details when `_OWN` permissions are involved
- `403 Forbidden` on RPC and WebSocket policy checks also names the missing discovery, invocation, subscribe, or publish rule
- `404 Not Found`: unknown REST paths name the requested path; missing resources return the resource-specific not-found message
- WebSocket auth failures are returned as OMLOX wrapper `error` events with code `10004`

Authentication failures return a `WWW-Authenticate: Bearer` header and the API error body.

## WebSocket Authentication

When auth is enabled:
- every WebSocket `subscribe` and `message` event must carry the JWT access token in `params.token`
- the hub authenticates and authorizes each message independently
- the WebSocket upgrade itself is intentionally allowed without an HTTP bearer header so the OMLOX `params.token` model can be used
- route-style REST permissions do not grant WebSocket topic access automatically; the `websocket` policy block must allow the topic

If a topic is valid but disabled by configuration, the WebSocket layer returns an OMLOX wrapper `error` event with code `10002` and a descriptive message instead of treating it as an unknown topic.

## Dex Development Setup

This repository includes a Dex fixture at [tools/dex/config.yaml](../tools/dex/config.yaml) and a matching permissions file at [config/auth/permissions.yaml](../config/auth/permissions.yaml).

`docker compose` starts Dex on port `5556` and configures the app container to verify Dex-issued tokens with:

- `AUTH_MODE=oidc`
- `AUTH_ISSUER=http://dex:5556/dex`
- `AUTH_AUDIENCE=open-location-cli`
- `AUTH_ROLES_CLAIM=email`

Included test users:

- `admin@example.com` / `testpass123`
- `reader@example.com` / `testpass123`
- `owner@example.com` / `testpass123`

Fetch a token:

```bash
curl -sS -X POST http://localhost:5556/dex/token \
  -u open-location-cli:cli-secret \
  -H 'Content-Type: application/x-www-form-urlencoded' \
  --data 'grant_type=password&scope=openid%20email%20profile&username=admin@example.com&password=testpass123'
```

Use the returned `access_token` as the bearer token when calling the hub.

## Other Providers

Keycloak and similar OIDC providers fit the same model if they expose:

- issuer discovery
- JWKS
- a stable audience for the hub
- a claim that can be mapped via `AUTH_ROLES_CLAIM`

For production deployments, use a role or group claim instead of the Dex development fixture's email-based mapping. The hub verifies JWT access tokens from the configured production IdP.

## RPC Security Guidance

For RPC in production:
- require JWT auth
- treat `GET /v2/rpc/available` as sensitive metadata
- grant `com.omlox.ping` and `com.omlox.identify` more broadly only if operators really need them
- grant `com.omlox.core.xcmd` only to tightly controlled roles or automation identities
- keep MQTT broker access narrow so user-facing applications cannot bypass the hub's policy and audit layer

## End-to-End Coverage

The integration suite boots Dex and the hub, obtains a bearer token from Dex, and proves:

- authenticated requests reach protected endpoints
- missing or invalid tokens return `401`
- insufficient permissions return `403`
- ownership-restricted routes reject tokens that lack owned-resource claims
