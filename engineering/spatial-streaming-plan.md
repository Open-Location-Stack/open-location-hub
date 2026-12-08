# Spatial streaming design and validation

The [runtime architecture](../docs/architecture.md) describes the deployed
Kafka pipeline. Use [GitHub issues](https://github.com/Open-Location-Stack/open-location-hub/issues)
to track changes. The validation criteria below cover partition balance,
recovery, event accuracy and delivery.

## Partition ownership

| Stage | Ownership | What to measure |
| --- | --- | --- |
| Observation ingress | Origin Hub, provider and source | Commit latency, rejected batches and lag by input partition, especially for a provider that multiplexes many assets. |
| Motion estimation | Origin Hub and trackable | Candidate volume, estimator lag, selected-source changes and checkpoint restore time. Multiple providers can feed one trackable. |
| Geofencing | Trackable, on its estimate partition | Candidate count, active memberships and overdue deadlines per partition. A large fence can span workers. Overlapping fences can raise the work per trackable. |
| Collision detection | One processor for one configured tracking area | Active samples, candidate pairs, deadline delay and peak worker lag under site density. Separate tracking areas can run independently. |
| Public gateway | One reader per gateway replica over its delivery topics | Projection lag, discrete-event parity and subscriber queues. Adding a gateway increases Kafka read load. |

Kafka preserves order within a partition. Fixed topic partition counts are
part of checkpoint compatibility. A change that remaps keys needs a versioned
topic generation or a stable shard mapping and an explicit offset barrier.
Verify ownership handoff, checkpoint recovery and deadline continuity before
using a new topology. Measure oldest pending input on the busiest partition
before and after adding workers.

## Validation workloads

- **Ingest and motion.** Use late, repeated and missing source timestamps,
  abrupt provider switches, inconsistent frames and known trajectories.
  Reconcile accepted observations, asset inputs and estimates using committed
  Kafka records. Check the estimator's per-asset sequence and covariance.
- **Geofencing.** Replay overlapping and wide fences, local and geographic
  frames, floor transitions, large jumps and expiry without new observations.
  Recover a pending deadline after worker reassignment and check that it
  produces one discrete transition.
- **Collision detection.** Use dense local UWB traces with peak active
  population, radius, expiry and provider or area changes. Record nearby pairs
  per estimate, service time and timer lateness. Test tracking-area boundaries
  independently when deployment relies on continuous coverage.
- **Configuration.** Commit multi-resource revisions, duplicate a relay
  delivery, and pause the database or broker. Check revision integrity and
  freshness limits. Measure the time from configuration commit to worker
  activation and report it separately from observation latency.
- **Recovery and delivery.** Interrupt a producer during a transaction, stop
  a worker after checkpoint commit, and test expired input offsets. Check
  discrete-event parity and gateway projection warm-up separately from
  position coalescing. A public reconnect starts a live subscription.
- **Deployment.** Verify database binding, topic configuration and per-role
  ACLs for both managed and external infrastructure. Use the
  [Kubernetes guide](../deploy/kubernetes/README.md).

The [airport functional profile](../connectors/replay/benchmarks/opensky-germany-2026-04-08/README.md#functional-profile)
is a repeatable smoke and pacing test. Record the input fixture, revision,
partition counts, worker counts, hardware, duration and observer results.
Read the [Perses dashboards](../deploy/observability/README.md) to identify
whether lag comes from queue wait, handler time or durable commit time.
Monitor the busiest partition and reconcile transition IDs across a restart.

## Pilot sizing

A proposed test shape is 10,000 active assets at 5 Hz, or 50,000 observations
per second sustained, with a 2× burst. At 300 bytes per observation a six-hour
window holds about 324 GB of payload, or 972 GB with three replicas, before
compression, Kafka overhead and derived topics. Measure the actual payload
size, compression, write amplification, candidate fan-out and state restore
time at the target density.

Provisional p99 targets are 100 ms from receipt to durable acceptance, 250 ms
from acceptance to a decision for on-time inputs, and 100 ms from configuration
commit to worker activation under steady load. Report configured rule dwell
separately. Set recovery objectives for broker quorum loss, database failover,
worker eviction and retention expiry before pilot signoff.

## Design work

- Evaluate bounded event-time reordering for motion, along with a policy for
  excessive clock skew. Configuration and observations have independent
  ordering. Re-evaluating a stationary trackable after a configuration change
  needs an explicit trigger and revision policy.
- Evaluate distributing a site's collision workload when its measured load
  exceeds one processor. Workspace isolation currently partitions spatial
  indexes and contact state within one worker. Distribution across workers
  must handle boundary overlap, moving assets, duplicate
  candidates, stable pair ownership and timer handoff. Demonstrate a drop in
  the busiest worker's oldest lag with event parity under peak density.
- Define how clients detect and recover gaps before introducing durable
  subscriber cursors. Test authorization, cursor retention and deduplication
  with disconnected clients and concurrent rule or ownership changes.
- Use isolated deployments for separate tenants until shared deployments
  demonstrate isolation across resources, observations, processing state,
  delivery, recovery and backups. See the [federation design](federation-plan.md)
  for cross-Hub work.
