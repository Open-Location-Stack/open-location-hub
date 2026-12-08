# Testing

Follow Red/Green TDD practices

## Required Validation Sequence

For contract, scaffolding, or integration changes, run the repo workflow in this order:

```bash
just bootstrap
just generate
just test-race
just check
```

For documentation-only changes:

```bash
# no test gate required
```

Use the exception only when the change does not modify code, generated files,
OpenAPI, SQL, runtime configuration, or any behavior that needs executable
verification.

## Unit tests
Run the standard Go test suite through the full repository gate:

```bash
just check
```

Covers config parsing/defaults, auth verification behavior, and MQTT topic mapping.
The trusted identity binding tests verify exact issuer and subject matching,
startup rejection of invalid manifests, and that routing claims cannot change
the bound FORMATION workspace or operator scope.
Covers CRS/georeferencing round trips, randomized globe-wide coordinate conversion cases, service-level publication behavior, and RPC bridge validation such as local built-in methods, aggregation behavior, and per-method authorization.
The unit-test packages now avoid shared process-global test state so `t.Parallel()` can be used broadly, including the runtime-entry and config suites.

## Race detector
Run the standard race-detector suite:

```bash
just test-race
```

This reuses the repository's `tools/bin/testable-packages` selection so it
tracks the same PROJ-dependent package rules as the standard test run inside `just check`.

## Lint and cleanliness
Run the contributor lint gate:

```bash
just lint
```

The lint stack now verifies:
- `go vet`
- `staticcheck`
- `govulncheck`
- `go mod tidy` leaves [go.mod](../go.mod) and [go.sum](../go.sum) unchanged
- `just generate` leaves [REST bindings](../internal/httpapi/gen/api.gen.go), [SQL bindings](../internal/storage/postgres/sqlcgen), and [event bindings](../internal/stream/pb) unchanged

## Dependency validation

CI reads Go 1.27.4 from `go.mod`. Its tool cache includes the runner architecture,
`go.mod`, and the lowercase `justfile`, so changes to the toolchain or pinned
bootstrap tools invalidate cached binaries. Both Go jobs use the same pins.
The verification job also runs `just build` explicitly. The Perses dashboards,
monitoring stack and their replay checks run separately from the Go integration suite.

Run Python dependency checks with:

```bash
just check-python
```

This checks all five `uv.lock` files against their manifests, installs the locked
dependencies, compiles connector scripts, checks imports and GTFS protobuf
serialization, and runs the UWB simulator, GTFS, and replay tests. Python 3.14 is
the only supported minor version. CI and `.python-version` select its current
stable patch, 3.14.7; manifests require `>=3.14.7,<3.15`. Update these pins together
when adopting a newer Python release.
After editing Python requirements, run `uv lock --project <directory>` before
validation. Use `uv lock --upgrade --project <directory>` for a dependency refresh.

Container builds use Go 1.27.4 and Alpine 3.24 for both build and runtime stages.
The Compose migration images and integration PROJ shim use the same Go patch.
The local Kafka profile uses PostgreSQL 17.11, Kafka 4.3.0, Mosquitto 2.1.2
and Dex 2.45.1. The repository pins connector Python to 3.14.7.
The demo monitoring images are declared in
[`deploy/observability/compose.yaml`](../deploy/observability/compose.yaml).
Review the dashboard and datasource schema together with Perses upgrades.

Run `just lint` to check reachable dependency vulnerabilities with `govulncheck`.

## Integration tests
Run integration tests with Docker/Testcontainers:

```bash
just test-int
```

The integration suite uses containerized PostgreSQL, Mosquitto and Dex to
verify migrations, auth, projection, REST ingest and public protocol behavior.
The tests skip if Docker is unavailable.

Run the [Alder Pump Works smoke test](../local-hub/README.md#local-formation-integration)
to check durable UWB and GPS ingest, default WGS84 motion delivery,
floor-specific fence transitions and a live fence edit. For load and recovery, run the
[airport functional profile](../connectors/replay/benchmarks/opensky-germany-2026-04-08/README.md#functional-profile)
on fresh topics. Verify that the Ingress Location Processor catches up.
Count committed observations, asset inputs and estimates, then compare fence
and collision transitions with the WebSocket observer. Transaction markers
also occupy offsets. Use a `read_committed` consumer to count records.

To exercise the configuration relay, commit one transaction that changes
multiple resources, roll back another, and commit a second revision.
Verify both published revisions, bundle digests and committed changes in
Kafka. Check event retention independently per topic and verify compaction
on the state topics.

The geofence routing test presents a motion estimate at revision 57 to a
watcher still at revision 54. It checks that routing times out before
evaluation, then uses the updated geometry once revision 57 is available.

## Notes

- `just generate` must run after OpenAPI changes so generated handler interfaces stay aligned.
- `just check` is the standard final validation gate and now owns the normal Go test run directly.
- Documentation-only changes do not require `just check` or `just test-race` unless they also touch executable or generated surfaces.
- CI now splits the regular verification path and the race-detector path into separate GitHub Actions jobs so the slower standard test and `just test-race` stages run concurrently; the regular verification job still runs generation checks, lint, unit/integration tests, and build validation.
- CRS builds require PROJ headers/libs plus a `pkg-config`-compatible binary.
- On macOS, PROJ installation currently relies on the repo-local `tools/bin/pkg-config` shim, so CRS behavior is not treated as a verified host-native path there.
- Linux and Docker builds install native PROJ packages and are the expected path for CRS behavior and its test coverage.
- GitHub Actions Ubuntu runners also need native PROJ packages before `just lint`, `just check`, or `just build`; the CI workflow installs `pkg-config`, `libproj-dev`, and `proj-data` explicitly.
- direct `go test` or `go build` runs should export `PKG_CONFIG="$PWD/tools/bin/pkg-config"` if `pkg-config` is not already available globally.
- Auth setup, Dex fixtures, and permission examples are documented in [docs/auth.md](../docs/auth.md).

## OMLOX behavior and processor recovery

`just test-unit` covers locating-rule selection, out-of-order observations,
projection, MQTT and WebSocket delivery queues and the fence and collision
state machines. The shared-provider regression checks independent trackable
locations after direct ingest and silent replay of committed observations. For
protocol changes, verify the sibling CLI's HTTP methods,
query parameters and 204 handling. Record live vendor interoperability
separately from local replays and adapter tests.

`TestKafkaProcessorsCommitTrailingTransactionMarkers` starts a single-node
Kafka broker in Testcontainers. It checks control-only commits, truncates a
caught-up partition through its trailing marker, and verifies that the router
and estimator resume with the existing estimate sequence. It also checks that
truncating unseen domain data stops the router. To reuse an already available
Kafka image in an isolated Docker context, set `HUB_TEST_KAFKA_IMAGE`. By default
the test uses the same Kafka version as the local Compose profile.

For Kafka processor changes, use the functional profile to check recovery
of active memberships, contacts and deadlines. Include floor and height
separation, a large jump outside candidate range and sample expiry. Verify
that restarting a worker preserves committed sequences and emits any pending
transition once. For collision recovery, use one processor with every input
partition for the selected site.
