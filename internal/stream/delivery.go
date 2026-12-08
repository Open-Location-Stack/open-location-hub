package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/ids"
	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/formation-res/open-location-hub/internal/observability"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"
)

// DeliveryTopics lists the source streams for the public gateway.
type DeliveryTopics struct {
	Estimates, Fences, Collisions string
	StateTTL                      time.Duration
	ExplicitTrackableProviders    ingest.ExplicitTrackableProviders
}

// Delivery publishes committed records to the local gateway.
type Delivery struct {
	client   *kgo.Client
	options  []kgo.Opt
	hubID    string
	policy   ingest.ExplicitTrackableProviders
	routes   map[string]string
	topicIDs map[string][16]byte
	tails    map[string]map[int32]kgo.Offset
	next     map[string]map[int32]kgo.Offset
}

const deliveryProbeInterval = 5 * time.Second

// OpenDelivery records the committed tail of each subscribed topic. Every
// gateway needs its own reader so its connected subscribers see the stream.
func OpenDelivery(ctx context.Context, cfg config.KafkaShadowConfig, hubID string, topics DeliveryTopics) (*Delivery, error) {
	options, err := kafkaClientOptions(cfg)
	if err != nil {
		return nil, err
	}
	delivery := &Delivery{
		options: options, hubID: hubID, policy: topics.ExplicitTrackableProviders,
		routes:   map[string]string{cfg.Topic: "observation"},
		topicIDs: make(map[string][16]byte),
		tails:    make(map[string]map[int32]kgo.Offset),
		next:     make(map[string]map[int32]kgo.Offset),
	}
	for kind, name := range map[string]string{"estimate": topics.Estimates, "fence": topics.Fences, "collision": topics.Collisions} {
		if name == "" {
			continue
		}
		if delivery.routes[name] != "" {
			return nil, fmt.Errorf("gateway requires separate stream topics")
		}
		delivery.routes[name] = kind
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	probe, err := kgo.NewClient(options...)
	if err != nil {
		return nil, err
	}
	defer probe.Close()
	since := time.Now().Add(-topics.StateTTL).UnixMilli()
	for topic, kind := range delivery.routes {
		metadata, err := topicMetadata(ctx, probe, topic)
		if err != nil {
			return nil, err
		}
		if metadata.TopicID == [16]byte{} {
			return nil, fmt.Errorf("gateway topic %q has no topic ID", topic)
		}
		delivery.topicIDs[topic] = metadata.TopicID
		offsets, err := topicCommittedOffsets(ctx, probe, topic, metadata, -1)
		if err != nil {
			return nil, fmt.Errorf("find committed gateway offsets for %s: %w", topic, err)
		}
		delivery.tails[topic] = offsets
		next := make(map[int32]kgo.Offset, len(offsets))
		for partition, tail := range offsets {
			next[partition] = tail
		}
		if topics.StateTTL > 0 && (kind == "observation" || kind == "estimate") {
			recent, err := topicCommittedOffsets(ctx, probe, topic, metadata, since)
			if err != nil {
				return nil, fmt.Errorf("find recent state offsets for %s: %w", topic, err)
			}
			for partition, offset := range recent {
				tail := offsets[partition]
				// A timestamp query can miss a partition with no recent data or
				// see a new append after the tail was sampled.
				if at := offset.EpochOffset().Offset; at >= 0 && at <= tail.EpochOffset().Offset {
					next[partition] = offset
				}
			}
		}
		delivery.next[topic] = next
	}
	if err := delivery.Reconnect(ctx); err != nil {
		return nil, err
	}
	return delivery, nil
}

// Close releases the Kafka reader. Run and Reconnect must have returned.
func (d *Delivery) Close() {
	if d.client != nil {
		d.client.Close()
		d.client = nil
	}
}

// Reconnect replaces the reader and seeks to the first unapplied offset of
// each partition. Topic identity and partition assignments must be unchanged.
// Run and Reconnect must be called serially.
func (d *Delivery) Reconnect(ctx context.Context) error {
	d.Close()
	partitions := make(map[string]map[int32]kgo.Offset, len(d.next))
	for topic, offsets := range d.next {
		partitions[topic] = make(map[int32]kgo.Offset, len(offsets))
		for partition, offset := range offsets {
			partitions[topic][partition] = offset
		}
	}
	client, err := kgo.NewClient(append(d.options,
		kgo.ConsumePartitions(partitions), kgo.ConsumeResetOffset(kgo.NoResetOffset()),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()), kgo.KeepControlRecords(),
	)...)
	if err != nil {
		return err
	}
	if err := d.checkTopics(ctx, client, true); err != nil {
		client.Close()
		return err
	}
	d.client = client
	return nil
}

func (d *Delivery) checkTopics(ctx context.Context, client *kgo.Client, verifyOffsets bool) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for topic, id := range d.topicIDs {
		metadata, err := topicMetadata(ctx, client, topic)
		if err != nil {
			return err
		}
		if err := d.verifyTopic(topic, id, metadata); err != nil {
			return err
		}
		if verifyOffsets {
			if err := d.verifyOffsets(ctx, client, topic, metadata); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Delivery) verifyTopic(topic string, id [16]byte, metadata kmsg.MetadataResponseTopic) error {
	if id != metadata.TopicID {
		return fmt.Errorf("gateway delivery topic %q changed identity", topic)
	}
	partitions := d.next[topic]
	if len(metadata.Partitions) != len(partitions) {
		return fmt.Errorf("gateway delivery topic %q changed partitions", topic)
	}
	for _, partition := range metadata.Partitions {
		if _, ok := partitions[partition.Partition]; !ok {
			return fmt.Errorf("gateway delivery topic %q changed partitions", topic)
		}
		err := kerr.ErrorForCode(partition.ErrorCode)
		if err == nil && partition.Leader < 0 {
			err = kerr.LeaderNotAvailable
		}
		if err != nil {
			return fmt.Errorf("gateway delivery topic %q partition %d: %w", topic, partition.Partition, err)
		}
	}
	return nil
}

func (d *Delivery) verifyOffsets(ctx context.Context, client *kgo.Client, topic string, metadata kmsg.MetadataResponseTopic) error {
	earliest, err := topicCommittedOffsets(ctx, client, topic, metadata, -2)
	if err != nil {
		return err
	}
	latest, err := topicCommittedOffsets(ctx, client, topic, metadata, -1)
	if err != nil {
		return err
	}
	for partition, offset := range d.next[topic] {
		next := offset.EpochOffset().Offset
		start, end := earliest[partition].EpochOffset().Offset, latest[partition].EpochOffset().Offset
		if next < start || next > end {
			return fmt.Errorf("gateway delivery offset %q partition %d offset %d outside retained bounds [%d,%d]", topic, partition, next, start, end)
		}
	}
	return nil
}

// Run applies committed input and decision records to the gateway.
func (d *Delivery) Run(ctx context.Context, service *hub.Service) error {
	telemetry := observability.RuntimeFromContext(ctx)
	checkAfter := time.Now().Add(deliveryProbeInterval)
	for ctx.Err() == nil {
		if !time.Now().Before(checkAfter) {
			if err := d.checkTopics(ctx, d.client, false); err != nil {
				return err
			}
			checkAfter = time.Now().Add(deliveryProbeInterval)
		}
		poll, cancel := context.WithDeadline(ctx, checkAfter)
		fetches := d.client.PollRecords(poll, 256)
		cancel()
		if ctx.Err() != nil {
			return nil
		}
		for _, failure := range fetches.Errors() {
			if failure.Topic != "" || !errors.Is(failure.Err, context.DeadlineExceeded) {
				return failure.Err
			}
		}
		for _, fetch := range fetches {
			for _, topic := range fetch.Topics {
				if topic.TopicID != [16]byte{} && topic.TopicID != d.topicIDs[topic.Topic] {
					return fmt.Errorf("gateway delivery topic %q changed identity", topic.Topic)
				}
			}
		}
		for record := range fetches.RecordsAll() {
			if !record.Attrs.IsControl() {
				if err := d.apply(ctx, service, telemetry, record); err != nil {
					return err
				}
			}
			d.next[record.Topic][record.Partition] = kgo.NewOffset().At(record.Offset + 1).WithEpoch(record.LeaderEpoch)
		}
	}
	return nil
}

func (d *Delivery) apply(ctx context.Context, service *hub.Service, telemetry *observability.Runtime, record *kgo.Record) error {
	stage := d.routes[record.Topic]
	if stage == "estimate" && (hasStreamHeader(record, fenceDeadlineHeader) || isCollisionControl(record)) {
		return nil
	}
	start := time.Now()
	publish := record.Offset >= d.tails[record.Topic][record.Partition].EpochOffset().Offset
	worker, outcome := "stream_delivery", "delivered"
	if publish {
		telemetry.RecordQueueWait(ctx, worker, max(0, start.Sub(record.Timestamp)))
	} else {
		worker, outcome = "stream_projection_restore", "restored"
	}
	if err := d.deliver(ctx, service, stage, record, publish); err != nil {
		if errors.Is(err, errImplicitTrackable) {
			telemetry.RecordStreamHandled(ctx, worker, stage, "none", "stream", "explicit_trackable_rejected")
			return nil
		}
		return fmt.Errorf("deliver %s partition %d offset %d: %w", record.Topic, record.Partition, record.Offset, err)
	}
	if publish {
		telemetry.RecordEndToEnd(ctx, stage, "kafka_append_to_gateway", time.Since(record.Timestamp))
	}
	telemetry.RecordStreamServiceTime(ctx, worker, stage, "none", "stream", time.Since(start))
	telemetry.RecordStreamHandled(ctx, worker, stage, "none", "stream", outcome)
	return nil
}

func (d *Delivery) deliver(ctx context.Context, service *hub.Service, stage string, record *kgo.Record, publish bool) error {
	switch stage {
	case "observation":
		var input streampb.Observation
		if err := proto.Unmarshal(record.Value, &input); err != nil {
			return err
		}
		if input.GetOriginHubId() != d.hubID {
			return nil
		}
		allowed, err := d.policy.AllowsReplay(&input)
		if err != nil {
			return err
		}
		if !allowed {
			return errImplicitTrackable
		}
		location, err := decodeObservationLocation(&input)
		if err != nil {
			return err
		}
		if input.Kind == Proximity && publish {
			var proximity gen.Proximity
			if err := json.Unmarshal(input.PayloadJson, &proximity); err != nil {
				return err
			}
			if err := service.ApplyStreamProximity(proximity); err != nil {
				return err
			}
		}
		return service.ApplyStreamLocation(ctx, location, record.Timestamp, input.Kind == Proximity, publish)
	case "estimate":
		var estimate streampb.MotionEstimate
		if err := proto.Unmarshal(record.Value, &estimate); err != nil {
			return err
		}
		if estimate.GetOriginHubId() != d.hubID {
			return nil
		}
		var location gen.Location
		if err := json.Unmarshal(estimate.LocationJson, &location); err != nil {
			return err
		}
		return service.ApplyStreamMotion(ctx, estimate.TrackableId, location, record.Timestamp, publish)
	case "fence":
		var transition streampb.FenceTransition
		if err := proto.Unmarshal(record.Value, &transition); err != nil {
			return err
		}
		source := transition.GetObservation()
		if source.GetOriginHubId() != d.hubID {
			return nil
		}
		if len(transition.EventId) != 32 {
			return fmt.Errorf("invalid fence transition identity")
		}
		var fence gen.Fence
		if err := json.Unmarshal(source.FenceJson, &fence); err != nil {
			return err
		}
		var location gen.Location
		if err := json.Unmarshal(source.LocationJson, &location); err != nil {
			return err
		}
		at := time.Unix(0, transition.OccurredAtUnixNano).UTC()
		event := gen.FenceEvent{
			Id: ids.EventUUID(at, [32]byte(transition.EventId)), FenceId: fence.Id, EventType: gen.RegionEntry,
			ProviderId: &location.ProviderId, TrackableId: &source.TrackableId, ForeignId: fence.ForeignId,
			Properties: fence.Properties, EntryTime: protoTime(transition.EnteredAtUnixNano),
		}
		if transition.Kind == streampb.FenceTransition_KIND_EXIT {
			event.EventType, event.ExitTime = gen.RegionExit, &at
		}
		return service.ApplyStreamFence(ctx, fence, event, location)
	case "collision":
		var transition streampb.CollisionTransition
		if err := proto.Unmarshal(record.Value, &transition); err != nil {
			return err
		}
		leading := transition.GetLeft()
		if leading.GetOriginHubId() != d.hubID {
			return nil
		}
		var event gen.CollisionEvent
		if err := json.Unmarshal(transition.CollisionEventJson, &event); err != nil {
			return err
		}
		if len(event.Collisions) > 0 && event.Collisions[0].Id.String() == transition.GetRight().GetTrackableId() {
			leading = transition.GetRight()
		}
		var location gen.Location
		if err := json.Unmarshal(leading.LocationJson, &location); err != nil {
			return err
		}
		return service.ApplyStreamCollision(event, gen.TrackableMotion{Id: leading.TrackableId, Location: location})
	default:
		return fmt.Errorf("unknown gateway stage %q", stage)
	}
}

func protoTime(nanos int64) *time.Time {
	value := time.Unix(0, nanos).UTC()
	return &value
}
