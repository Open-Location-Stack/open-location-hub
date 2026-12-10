# Open Location Hub monitoring

Follow the [local Kafka setup](../../local-hub/README.md) and start the project
with `just compose-shadow-monitoring-up`. Include
`deploy/observability/compose.hub.yaml` in the Compose command that launches
each processor. Pass the persisted `HUB_ID` to each processor so the dashboard
Hub filter includes both the gateway and its workers.

Perses provisions the Hub project, datasource and five dashboards from
[`resources/`](resources) at startup. Open the
[Open Location Hub project](http://localhost:8090/projects/location-hub).
For the airport replay, start with **Pipeline overview**. Compare arrivals,
completed work, queue waits and drops. Use **Worker performance** to isolate
the stage, operation or instance and compare queue, handler and commit
latency. The REST section groups requests by route template and method, and
the RPC section groups them by operation. **Rule state machines** shows
evaluation rate, count, p50/p95/p99 and transitions separately for fence
membership and collision pairs. **Configuration and
recovery** and **Realtime delivery** cover outbox, restore and subscriber
behavior. Panels for observations, asset inputs, estimates and configuration
revisions use different units. Rate and range counts use the exported
cumulative counters. Use committed Kafka records for exact reconciliation.

Prometheus preserves process identity on cumulative OTLP metrics through
`job` and `instance`. It also promotes `hub.id` and
`deployment.environment.name` for dashboard filters. The seven-day local
Prometheus retention covers metrics history. Kafka event retention is
configured separately. The local Alertmanager receives alerts for sustained
drops and missing Hub telemetry. It uses a local receiver with no external
delivery destinations.

When adding replicas, compare worker service time across instances in Perses
and check partition lag with Kafka's consumer group tools. A large backlog
on one partition can persist while other workers have spare capacity.
Check checkpoint restore time after reassignment and use the gateway's
subscriber drop metrics to distinguish slow live clients from processor
backlog. Consult the [partition ownership guide](../../engineering/spatial-streaming-plan.md#partition-ownership)
before changing worker counts.

Use the `hub_compose` function from the local setup guide to check the running
monitoring configuration.

```bash
percli lint -d deploy/observability/resources
hub_compose exec prometheus promtool check config /etc/prometheus/prometheus.yaml
hub_compose exec alertmanager amtool check-config /etc/alertmanager/alertmanager.yaml
curl -fsS http://localhost:8090/api/v1/projects/location-hub/dashboards
```

Run `promtool test rules deploy/observability/rules.test.yaml` to verify alert
behavior without waiting for a live fault.

When using a shared monitoring stack, preserve the documented metric
translation and resource labels. Scope Prometheus access through a read-only
query proxy or backend authorization and put the Perses UI behind
authentication. The demo publishes Perses on the loopback interface.
