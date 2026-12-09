# Deploy on Hetzner

Use the [Kubernetes deployment guide](../kubernetes/README.md) to deploy the
Hub on a Hetzner cluster. It covers managed or existing PostgreSQL and Kafka,
the gateway and processors, and connection to a shared OpenTelemetry Collector.

Expose REST and WebSocket through the Hub ingress. Keep PostgreSQL, Kafka
and the worker health listeners on the private network. Use the
[monitoring guide](../observability/README.md) to check the busiest
partitions and scale worker deployments independently where supported.
