package stream

import (
	"bytes"
	"fmt"
	"math"

	"github.com/formation-res/open-location-hub/internal/hub"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
)

type collisionPairPartition struct {
	pairs    map[string]*collisionPair
	frontier *streampb.CollisionPairFrontier
}

func applyCollisionPairCheckpoint(state *collisionPairPartition, record *kgo.Record) error {
	if bytes.Equal(record.Key, frontierKey) {
		state.frontier = new(streampb.CollisionPairFrontier)
		return proto.Unmarshal(record.Value, state.frontier)
	}
	if len(record.Key) == 0 {
		return fmt.Errorf("unkeyed collision pair checkpoint")
	}
	if record.Key[0] == 0 {
		return nil
	}
	if record.Value == nil {
		delete(state.pairs, string(record.Key))
		return nil
	}
	var value streampb.CollisionPairCheckpoint
	if err := proto.Unmarshal(record.Value, &value); err != nil {
		return err
	}
	if err := validatePairSamples(value.Left, value.Right); err != nil {
		return err
	}
	if !bytes.Equal(record.Key, collisionPairKey(value.Left, value.Right)) {
		return fmt.Errorf("misplaced collision pair checkpoint")
	}
	if value.PhysicalArea > uint32(hub.FenceOutside) ||
		value.EvaluatedAtUnixNano < max(value.Left.ProcessedAtUnixNano, value.Right.ProcessedAtUnixNano) ||
		value.StartedAtUnixNano < 0 || value.StartedAtUnixNano > value.EvaluatedAtUnixNano ||
		math.IsNaN(value.CenterDistanceMeters) || math.IsInf(value.CenterDistanceMeters, 0) || value.CenterDistanceMeters < 0 ||
		(value.LeadingTrackableId != value.Left.TrackableId && value.LeadingTrackableId != value.Right.TrackableId) {
		return fmt.Errorf("invalid collision pair checkpoint")
	}
	left, err := mergeCollisionPose(nil, value.Left)
	if err != nil {
		return err
	}
	right, err := mergeCollisionPose(nil, value.Right)
	if err != nil {
		return err
	}
	pair := &collisionPair{
		left: left, right: right, startedAt: timestampOrZero(value.StartedAtUnixNano), evaluatedAt: timestampOrZero(value.EvaluatedAtUnixNano),
		distance: value.CenterDistanceMeters, leading: value.LeadingTrackableId,
		deadlines: hub.FenceDeadlines{Area: hub.FenceArea(value.PhysicalArea),
			Tolerance: timestampOrZero(value.ToleranceDeadlineUnixNano), Outside: timestampOrZero(value.OutsideDeadlineUnixNano)},
	}
	if next := pair.nextDeadline(); !next.IsZero() && !next.After(pair.evaluatedAt) {
		return fmt.Errorf("collision pair checkpoint contains an already expired deadline")
	}
	if expiry := pair.deadlines.Next(); !expiry.IsZero() && (pair.startedAt.IsZero() || !value.Left.Eligible || !value.Right.Eligible) {
		return fmt.Errorf("collision deadline has no eligible active pair")
	}
	state.pairs[string(record.Key)] = pair
	return nil
}

func (s *checkpointStore) collisionPairRecords(batch map[int32]*collisionPairPartition) ([]*kgo.Record, error) {
	var records []*kgo.Record
	for partition, updates := range batch {
		for key, state := range updates.pairs {
			var value []byte
			if state != nil {
				var err error
				value, err = proto.Marshal(&streampb.CollisionPairCheckpoint{
					Left: state.left.sample, Right: state.right.sample, EvaluatedAtUnixNano: nanosOrZero(state.evaluatedAt),
					StartedAtUnixNano: nanosOrZero(state.startedAt), PhysicalArea: uint32(state.deadlines.Area),
					ToleranceDeadlineUnixNano: nanosOrZero(state.deadlines.Tolerance), OutsideDeadlineUnixNano: nanosOrZero(state.deadlines.Outside),
					CenterDistanceMeters: state.distance, LeadingTrackableId: state.leading,
				})
				if err != nil {
					return nil, err
				}
			}
			records = append(records, &kgo.Record{Topic: s.topic, Partition: partition, Key: []byte(key), Value: value})
		}
		if updates.frontier == nil {
			continue
		}
		frontier, err := proto.Marshal(updates.frontier)
		if err != nil {
			return nil, err
		}
		records = append(records, &kgo.Record{Topic: s.topic, Partition: partition, Key: frontierKey, Value: frontier})
	}
	return records, nil
}
