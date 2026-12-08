package stream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
)

func TestCollisionPairMergesSampleVersionsAndRestoresExit(t *testing.T) {
	t.Parallel()
	start := time.Unix(1700000000, 0).UTC()
	leftID := "1c97b198-172a-4154-899a-e3502d24d605"
	rightID := "27cf029a-2888-42c2-9126-647ba9e6cd11"
	left1 := pairSample(t, leftID, 1, 0, start)
	right1 := pairSample(t, rightID, 1, 0.0002, start)
	pair, events, _, err := evaluateCollisionPair(pairInput(left1, right1, rightID), nil, start)
	requireCollisionTransition(t, events, err, gen.CollisionStart, start, rightID)

	nextAt := start.Add(time.Second)
	left2 := pairSample(t, leftID, 2, 0.0003, nextAt)
	pair, events, _, err = evaluateCollisionPair(pairInput(left2, right1, leftID), pair, nextAt)
	requireCollisionTransition(t, events, err, gen.Colliding, nextAt, leftID)
	dupe, events, _, err := evaluateCollisionPair(pairInput(left2, right1, rightID), pair, nextAt)
	if err != nil || dupe != pair || len(events) != 0 {
		t.Fatalf("duplicate samples changed the state: %v, %v", events, err)
	}

	departureAt := start.Add(2 * time.Second)
	right2 := pairSample(t, rightID, 2, 0.3, departureAt)
	pair, events, _, err = evaluateCollisionPair(pairInput(left1, right2, rightID), pair, departureAt)
	deadline := departureAt.Add(8 * time.Second)
	if err != nil || len(events) != 0 || pair.left.sample != left2 || pair.right.sample != right2 || !pair.nextDeadline().Equal(deadline) {
		t.Fatalf("departure did not merge the latest two samples and start the exit timer: %v, %v", events, err)
	}

	key := collisionPairKey(left2, right2)
	store := checkpointStore{topic: "pair-state"}
	checkpoints, err := store.collisionPairRecords(map[int32]*collisionPairPartition{
		0: {pairs: map[string]*collisionPair{string(key): pair}, frontier: &streampb.CollisionPairFrontier{NextOffset: 12}},
	})
	if err != nil {
		t.Fatal(err)
	}
	restored := &collisionPairPartition{pairs: make(map[string]*collisionPair)}
	for _, checkpoint := range checkpoints {
		if err := applyCollisionPairCheckpoint(restored, checkpoint); err != nil {
			t.Fatal(err)
		}
	}
	generation := collisionPairVersionID(left2, right2)
	pair = restored.pairs[string(key)]
	stale := &streampb.CollisionPairInput{DeadlineAtUnixNano: deadline.UnixNano(), DeadlineGeneration: collisionPairVersionID(left2, right1)}
	if same, got, _, err := evaluateCollisionPair(stale, pair, deadline); err != nil || same != pair || len(got) != 0 {
		t.Fatalf("obsolete timer changed checkpoint: %v, %v", got, err)
	}
	live := &streampb.CollisionPairInput{DeadlineAtUnixNano: deadline.UnixNano(), DeadlineGeneration: generation}
	pair, events, _, err = evaluateCollisionPair(live, pair, deadline.Add(time.Second))
	end := requireCollisionTransition(t, events, err, gen.CollisionEnd, deadline, rightID)
	if end.EndTime == nil || !end.EndTime.Equal(deadline) || end.StartTime == nil || !end.StartTime.Equal(start) {
		t.Fatalf("exit timestamps did not survive recovery: %+v", end)
	}
	if _, got, _, err := evaluateCollisionPair(live, pair, deadline); err != nil || len(got) != 0 {
		t.Fatalf("deadline retry repeated the exit: %v, %v", got, err)
	}
	_, late, _, err := evaluateCollisionPair(pairInput(left1, right1, rightID), nil, start.Add(2*time.Minute))
	if err != nil || len(late) != 0 {
		t.Fatalf("expired records recreated a contact after cleanup: %v, %v", late, err)
	}
}

func TestCollisionProcessorJoinsLocationsFromDifferentPartitions(t *testing.T) {
	t.Parallel()
	left, right := uuid.New(), uuid.New()
	configuration := newLocatingConfiguration(1)
	configuration.geometry = &fenceConfiguration{}
	configuration.geometry.rebuild()
	for _, id := range []uuid.UUID{left, right} {
		shard := &configuration.shards[configurationShard(id.String())]
		if shard.trackables == nil {
			shard.trackables = make(map[string]gen.Trackable)
		}
		shard.trackables[id.String()] = gen.Trackable{Id: id, Radius: proto.Float64(50)}
	}
	watch := &ConfigurationWatch{hubID: "hub"}
	watch.cache.Store(configuration)
	worker := &CollisionProcessor{
		watch: watch, providers: map[string]struct{}{"gps": {}}, ttl: time.Minute,
		site: newCollisionSite(), store: &checkpointStore{topic: "state"}, outputTopic: "transitions",
		deadlines: deadlineQueue[*collisionPair]{byKey: make(map[string]*deadlineItem[*collisionPair])},
		sampleDeadlines: deadlineQueue[*streampb.CollisionSample]{
			byKey: make(map[string]*deadlineItem[*streampb.CollisionSample]),
		},
	}
	at := time.Unix(1700000000, 0).UTC()
	changes := make(map[string]*collisionPair)
	for partition, id := range []uuid.UUID{left, right} {
		estimate := collisionTestEstimate(t, id.String(), 1, 0.0001*float64(partition))
		payload, err := proto.Marshal(estimate)
		if err != nil {
			t.Fatal(err)
		}
		records, err := worker.processLocation(context.Background(), &kgo.Record{
			Partition: int32(partition), Key: []byte(trackableStreamKey("hub", id.String())), Value: payload, Timestamp: at,
		}, changes)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range records {
			if record.Topic == worker.outputTopic {
				var transition streampb.CollisionTransition
				if err := proto.Unmarshal(record.Value, &transition); err != nil {
					t.Fatal(err)
				}
				requireCollisionTransition(t, []*streampb.CollisionTransition{&transition}, nil, gen.CollisionStart, at, right.String())
			}
		}
	}
	if len(changes) != 1 || len(worker.site.byAsset[left.String()]) != 1 || len(worker.site.byAsset[right.String()]) != 1 {
		t.Fatalf("expected one active pair from the two partitions, got %d changes", len(changes))
	}
}

func TestCollisionProcessorIsolatesWorkspaceAcrossCheckpointReplay(t *testing.T) {
	t.Parallel()
	at := time.Unix(1700000000, 0).UTC()
	cfg := newLocatingConfiguration(1)
	cfg.geometry = &fenceConfiguration{}
	cfg.geometry.rebuild()
	type track struct {
		id, provider, workspace string
	}
	groups := make([][2]track, 3)
	for i, owner := range []string{"workspace-a", "workspace-b", ""} {
		provider := owner
		if provider == "" {
			provider = "gps"
		}
		providerShard := &cfg.shards[configurationShard(provider)]
		setWorkspace(&providerShard.providerWorkspace, provider, owner)
		for j := range groups[i] {
			id := uuid.New()
			trackShard := &cfg.shards[configurationShard(id.String())]
			if trackShard.trackables == nil {
				trackShard.trackables = make(map[string]gen.Trackable)
			}
			trackShard.trackables[id.String()] = gen.Trackable{Id: id, Radius: proto.Float64(50)}
			setWorkspace(&trackShard.trackWorkspace, id.String(), owner)
			groups[i][j] = track{id.String(), provider, owner}
		}
	}
	watch := &ConfigurationWatch{hubID: "hub"}
	watch.cache.Store(cfg)
	worker := &CollisionProcessor{
		watch: watch, providers: map[string]struct{}{"workspace-a": {}, "workspace-b": {}, "gps": {}}, ttl: time.Minute,
		store: &checkpointStore{topic: "state"}, outputTopic: "transitions",
	}
	worker.restoreSite(newCollisionSite())
	changes := make(map[string]*collisionPair)
	var samples []*kgo.Record
	submit := func(input track, sequence uint64, at time.Time) []*streampb.CollisionTransition {
		t.Helper()
		estimate := collisionTestEstimate(t, input.id, sequence, 0.0001)
		estimate.ConfigurationRevision = proto.Int64(cfg.revision)
		estimate.WorkspaceId = input.workspace
		var location gen.Location
		if err := json.Unmarshal(estimate.LocationJson, &location); err != nil {
			t.Fatal(err)
		}
		location.ProviderId = input.provider
		locationJSON, err := json.Marshal(location)
		if err != nil {
			t.Fatal(err)
		}
		estimate.LocationJson = locationJSON
		payload, err := proto.Marshal(estimate)
		if err != nil {
			t.Fatal(err)
		}
		records, err := worker.processLocation(t.Context(), &kgo.Record{
			Key: []byte(trackableStreamKey("hub", input.id)), Value: payload, Timestamp: at,
		}, changes)
		if err != nil {
			t.Fatal(err)
		}
		var events []*streampb.CollisionTransition
		for _, record := range records {
			switch record.Topic {
			case worker.outputTopic:
				event := new(streampb.CollisionTransition)
				if err := proto.Unmarshal(record.Value, event); err != nil {
					t.Fatal(err)
				}
				if event.Left.WorkspaceId != input.workspace || event.Right.WorkspaceId != input.workspace {
					t.Fatalf("unexpected workspace in collision transition: %v", event)
				}
				events = append(events, event)
			case worker.store.topic:
				samples = append(samples, record)
			}
		}
		return events
	}

	for _, pair := range groups {
		if events := submit(pair[0], 1, at); len(events) != 0 {
			t.Fatalf("first track in %q collided with another workspace", pair[0].workspace)
		}
		requireCollisionTransition(t, submit(pair[1], 1, at), nil, gen.CollisionStart, at, pair[1].id)
	}
	forged := groups[0][0]
	forged.provider, forged.workspace = "workspace-b", "workspace-b"
	if got := submit(forged, 2, at); len(got) != 0 || len(samples) != 6 || len(changes) != 3 {
		t.Fatal("an estimate with the wrong owner wrote collision output or state")
	}
	if got := string(samples[4].Key); got != collisionSamplePrefix+groups[2][0].id {
		t.Fatalf("legacy sample key changed: %q", got)
	}

	restored := newCollisionSite()
	for _, record := range samples {
		if err := restored.applySampleCheckpoint(record, watch.hubID); err != nil {
			t.Fatal(err)
		}
	}
	checkpoints, err := worker.store.collisionPairRecords(map[int32]*collisionPairPartition{0: {pairs: changes}})
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range checkpoints {
		if err := applyCollisionPairCheckpoint(restored.pairs, record); err != nil {
			t.Fatal(err)
		}
	}
	worker.restoreSite(restored)
	if len(restored.samples) != 6 || len(restored.trees) != 3 || len(restored.pairs.pairs) != 3 {
		t.Fatal("checkpoint replay did not restore three separate workspaces")
	}
	after := at.Add(time.Second)
	for _, pair := range groups {
		requireCollisionTransition(t, submit(pair[0], 2, after), nil, gen.Colliding, after, pair[0].id)
	}

	// Legacy checkpoint bytes cannot acquire authority when an asset is adopted.
	adopted := groups[2][0].id
	shard := &cfg.shards[configurationShard(adopted)]
	setWorkspace(&shard.trackWorkspace, adopted, "workspace-a")
	worker.restoreSite(restored)
	if restored.samples[adopted] != nil || len(restored.pairs.pairs) != 2 || len(restored.byAsset[adopted]) != 0 {
		t.Fatal("legacy collision state survived adoption into an owned workspace")
	}
}

func TestCollisionPairRejectsDifferentWorkspaceSamples(t *testing.T) {
	t.Parallel()
	at := time.Unix(1700000000, 0).UTC()
	left := pairSample(t, "1c97b198-172a-4154-899a-e3502d24d605", 1, 0, at)
	right := pairSample(t, "27cf029a-2888-42c2-9126-647ba9e6cd11", 1, 0, at)
	left.WorkspaceId, right.WorkspaceId = "workspace-a", "workspace-b"
	if _, events, _, err := evaluateCollisionPair(pairInput(left, right, right.TrackableId), nil, at); err == nil || len(events) != 0 {
		t.Fatalf("mixed-workspace collision input was accepted: %v, %v", events, err)
	}
	value, err := proto.Marshal(&streampb.CollisionPairCheckpoint{Left: left, Right: right})
	if err != nil {
		t.Fatal(err)
	}
	state := &collisionPairPartition{pairs: make(map[string]*collisionPair)}
	if err := applyCollisionPairCheckpoint(state, &kgo.Record{Key: collisionPairKey(left, right), Value: value}); err == nil || len(state.pairs) != 0 {
		t.Fatalf("mixed-workspace checkpoint was accepted: %v", err)
	}
}

func pairSample(t *testing.T, id string, seq uint64, longitude float64, at time.Time) *streampb.CollisionSample {
	t.Helper()
	estimate := collisionTestEstimate(t, id, seq, longitude)
	return &streampb.CollisionSample{
		EstimateId: estimate.EventId, OriginHubId: "hub", TrackableId: id, Sequence: seq, ConfigurationRevision: 9,
		ProcessedAtUnixNano: at.UnixNano(), ExpiresAtUnixNano: at.Add(time.Minute).UnixNano(),
		LocationJson: estimate.LocationJson, RadiusMeters: 50, ToleranceTimeoutNanos: -1,
		ExitDelayNanos: int64(8 * time.Second), Eligible: true,
	}
}

func pairInput(left, right *streampb.CollisionSample, updated string) *streampb.CollisionPairInput {
	return &streampb.CollisionPairInput{Left: left, Right: right, UpdatedTrackableId: updated}
}

func requireCollisionTransition(t *testing.T, events []*streampb.CollisionTransition, err error, kind gen.CollisionEventCollisionType, at time.Time, leading string) gen.CollisionEvent {
	t.Helper()
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one %s transition: got %v, %v", kind, events, err)
	}
	var event gen.CollisionEvent
	if err := json.Unmarshal(events[0].CollisionEventJson, &event); err != nil {
		t.Fatal(err)
	}
	if event.CollisionType != kind || event.CollisionTime == nil || !event.CollisionTime.Equal(at) ||
		len(event.Collisions) != 2 || event.Collisions[0].Id.String() != leading ||
		event.Id.Version() != uuid.Version(7) || bytes.Equal(events[0].EventId, events[0].CauseId) {
		t.Fatalf("unexpected %s event: %+v", kind, event)
	}
	return event
}

func collisionTestEstimate(t *testing.T, id string, sequence uint64, longitude float64) *streampb.MotionEstimate {
	t.Helper()
	result := routingTestEstimate(t, id, sequence, longitude, nil)
	event := sha256.Sum256(fmt.Appendf(nil, "%s:%d", id, sequence))
	result.EventId = event[:]
	return result
}
