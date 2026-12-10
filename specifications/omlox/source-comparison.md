# OMLOX source comparison, 29 September 2026

The local checkout of `omlox-api-documentation` supplies useful machine-readable
API material, but its default-branch document is not newer than the downloaded
published specification.

| Source inspected | Finding |
| --- | --- |
| Downloaded `omlox-hub-spec_20112_V200_Aug23.pdf` | Published Hub 2.0.0, August 2023. This remains the behavioral baseline. |
| Git `main`, `49a887a`, `omlox-Hub-spec_20112_d200_Feb23.docx` | February 2023 review draft. Recent repository commits do not make this an August-2023-or-later specification. |
| Git `main`, `omlox_Hub_API_2.0.0.json` | OpenAPI 3.0.2 describing Hub API 2.0.0. Valuable for REST paths, query parameters, and response shapes. The repository explicitly defers to the final specification. |
| Git `develop`, `d7c3919`, LaTeX 2.0.1 draft | March 2026 conversion work. It retains older draft wording in several places; the version label alone does not establish a newer published behavioral baseline. |
| Git `develop`, archived August 2023 PDF | All 131 extracted pages match the downloaded published PDF after removing the download watermark and PDF-generation footer. This is a text comparison, not a claim of byte-identical PDFs. |

The main-branch JSON is byte-identical to both develop's working
`omlox_Hub_API.json` and its archived released `omlox_Hub_API-2.0.0.json`.

## Material differences between sources

- The older prose uses `/v1/ws/socket`; the published document uses `/v2/ws/socket`.
- The older prose omits the published `proximity_updates` WebSocket subsection
  (13.6.7) and the XCMD_BC broadcast RPC topic
  `/omlox/jsonrpc/rpc/com.omlox.core.xcmd/broadcast`.
- RPC caller-interface wording differs between the drafts and the published text.
- The JSON zone-creation description says a supplied ID is replaced. The published
  API permits caller-provided IDs; the implementation preserves them.
- The JSON makes collision `position` and `geometry` optional; published section
  6.7.1 requires both. The repository contract requires them.
- The JSON describes WebSocket payload elements as strings and combines numeric
  error codes with text enum values. Actual protocol objects and numeric codes
  follow the published protocol sections.
- An older restriction that `provider_id` must be null on trackable fence events
  was removed from the published document. Provider identity is retained.
- The JSON omits RPC and some GeoJSON WebSocket variants. Those are specified in
  the published prose and companion protocol documents.
- JSON `PUT /ws/socket` is a placeholder for a WebSocket channel, not a missing
  REST write operation. The server upgrades `GET /v2/ws/socket`.
- Both the published object table and JSON restrict `collision_area` to
  `LineString | Point`, while chapter 11 describes an intersection area. This
  implementation encodes the overlap boundary as a closed LineString and a
  tangent contact as a Point.
- Fence object-field wording on default tolerance timeouts is internally
  inconsistent. The explicit note in section 8.2.1.4 and transition table 13 govern
  runtime behavior. Section 10.1 uses the fence's own timeout despite looser
  descriptions of provider/trackable `fence_timeout` fields.

## Repository behavior

See the [integration notes](../../docs/omlox-0.2-integration-compatibility.md)
for the current REST and transport behavior and the
[Kafka architecture](../../docs/architecture.md) for processing and delivery
boundaries. The companion fence and trackable notes describe the current
timer, geometry and membership behavior.
