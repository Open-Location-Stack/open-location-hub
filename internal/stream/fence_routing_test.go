package stream

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
)

func TestFenceEvaluationsIncludeDepartedMembership(t *testing.T) {
	t.Parallel()
	fence := routingTestFence(t, 0, 50)
	cfg := routingTestConfig(fence)
	at := time.Unix(1700000000, 0)
	estimate := routingTestEstimate(t, "asset", 2, 0.2, nil)
	evaluations, err := fenceEvaluations(context.Background(), estimate, []string{fence.Id.String()}, cfg, at.UnixNano())
	if err != nil || len(evaluations) != 1 || evaluations[0].FenceId != fence.Id.String() || evaluations[0].AssetSequence != 2 {
		t.Fatalf("departed membership was not evaluated: %v %v", evaluations, err)
	}
	withoutMembership, err := fenceEvaluations(context.Background(), estimate, nil, cfg, at.UnixNano())
	if err != nil || len(withoutMembership) != 0 {
		t.Fatalf("unrelated fence evaluated an outside asset: %v %v", withoutMembership, err)
	}
}

func TestGeofenceWaitsForMotionConfiguration(t *testing.T) {
	t.Parallel()
	oldFence := routingTestFence(t, 0.2, 50)
	old := routingTestConfig(oldFence)
	old.revision = 54
	watcher := &ConfigurationWatch{hubID: "hub"}
	watcher.cache.Store(old)
	worker := &GeofenceProcessor{configuration: watcher}

	estimate := routingTestEstimate(t, "asset", 51, 0, nil)
	estimate.ConfigurationRevision = proto.Int64(57)
	estimate.EventId = make([]byte, 32)
	estimate.EventId[0] = 51
	payload, err := proto.Marshal(estimate)
	if err != nil {
		t.Fatal(err)
	}
	record := &kgo.Record{Key: []byte(trackableStreamKey("hub", "asset")), Value: payload, Timestamp: time.Unix(1700000000, 0)}
	previous, updates := &partitionMemberships{}, &partitionMemberships{}
	inputs, err := worker.evaluations(context.Background(), time.Now(), record, previous, updates)
	if len(inputs) != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("motion was routed before its configuration became available: %v, %v", inputs, err)
	}

	movedFence := routingTestFence(t, 0, 50)
	movedFence.Id = oldFence.Id
	current := old.withChanges(57, []locatingChange{{kind: "fence", id: movedFence.Id.String(), fence: movedFence}})
	timer := time.AfterFunc(5*time.Millisecond, func() { watcher.cache.Store(current) })
	defer timer.Stop()
	inputs, err = worker.evaluations(context.Background(), time.Now().Add(time.Second), record, previous, updates)
	if err != nil || len(inputs) != 1 || inputs[0].ConfigurationRevision != 57 || inputs[0].FenceId != movedFence.Id.String() {
		t.Fatalf("motion was not routed using its available configuration and geometry: %v, %v", inputs, err)
	}
}

func TestFenceRouterCancelsOnFloorChangeOrDeletion(t *testing.T) {
	t.Parallel()
	fence := routingTestFence(t, 0, 50)
	floor := 1.0
	fence.Floor = &floor
	config := routingTestConfig(fence)
	at := time.Unix(1700000000, 0)
	newFloor := 2.0
	cases := []struct {
		name   string
		floor  *float64
		config *locatingConfiguration
	}{
		{"floor", &newFloor, config},
		{"removed", &floor, config.withChanges(config.revision+1, []locatingChange{{kind: "fence", id: fence.Id.String(), remove: true}})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			location := routingTestEstimate(t, "asset", 2, 0, tc.floor)
			records, err := fenceEvaluations(context.Background(), location, []string{fence.Id.String()}, tc.config, at.Add(time.Second).UnixNano())
			if err != nil || len(records) != 1 {
				t.Fatalf("cancellation did not release membership: %d, %v", len(records), err)
			}
			if records[0].Action != streampb.FenceEvaluation_ACTION_CANCEL {
				t.Fatalf("unexpected routing action: %v", records[0])
			}
		})
	}
}

func TestFenceRouterWrapsTrackableExtentAtAntimeridian(t *testing.T) {
	t.Parallel()
	fence := routingTestFence(t, 179.999, 100)
	config := routingTestConfig(fence)
	config.shards[configurationShard("asset")].trackables = map[string]gen.Trackable{"asset": {Radius: proto.Float64(200)}}
	estimate := routingTestEstimate(t, "asset", 1, -179.999, nil)
	records, err := fenceEvaluations(context.Background(), estimate, nil, config, time.Unix(1700000000, 0).UnixNano())
	if err != nil || len(records) != 1 {
		t.Fatalf("wrapped trackable extent did not reach the nearby fence: %d, %v", len(records), err)
	}
}

func TestWorkspaceFenceRoutingActivatesOwnershipWithTheRevision(t *testing.T) {
	t.Parallel()
	const workspace = "gps"
	const asset = "00000000-0000-4000-8000-000000000201"
	legacy := routingTestFence(t, 0, 100)
	own := routingTestFence(t, 0, 100)
	foreign := routingTestFence(t, 0, 100)
	old := routingTestConfig(legacy)
	row := func(kind, id, owner string, payload any) *streampb.ConfigurationRevision_Change {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{"id": id, "payload": payload, "workspace_id": owner})
		if err != nil {
			t.Fatal(err)
		}
		return &streampb.ConfigurationRevision_Change{ResourceKind: kind, Operation: "INSERT", CurrentJson: encoded}
	}
	changes, err := decodeLocatingChanges([]*streampb.ConfigurationRevision_Change{
		row("location_provider", workspace, workspace, gen.LocationProvider{Id: workspace, Type: "gps"}),
		row("trackable", asset, workspace, map[string]any{"id": asset, "type": "virtual"}),
		row("fence", own.Id.String(), workspace, own),
		row("fence", foreign.Id.String(), "workspace-b", foreign),
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	config := old.withChanges(8, changes)
	if prior, ok := old.workspaceForAsset(workspace, asset); !ok || prior != "" {
		t.Fatal("activation changed the previous snapshot")
	}
	estimate := routingTestEstimate(t, asset, 1, 0, nil)
	estimate.WorkspaceId = workspace
	processed := time.Unix(1700000000, 0).UnixNano()
	// Restore an active foreign candidate as well as a completely overlapping fence.
	inputs, err := fenceEvaluations(t.Context(), estimate, []string{foreign.Id.String()}, config, processed)
	if err != nil || len(inputs) != 1 || inputs[0].FenceId != own.Id.String() || inputs[0].GetWorkspaceId() != workspace {
		t.Fatalf("expected a single owned fence evaluation, got %v, %v", inputs, err)
	}
	estimate.WorkspaceId = "workspace-b"
	if inputs, err := fenceEvaluations(t.Context(), estimate, nil, config, processed); err != nil || len(inputs) != 0 {
		t.Fatalf("mismatched estimate ownership produced a fence evaluation: %v, %v", inputs, err)
	}
	watch := &ConfigurationWatch{}
	watch.cache.Store(config.withChanges(9, []locatingChange{{kind: "fence", id: own.Id.String(), remove: true}}))
	worker := &GeofenceProcessor{configuration: watch}
	deadline := &streampb.FenceEvaluation{Action: streampb.FenceEvaluation_ACTION_DEADLINE, WorkspaceId: workspace}
	next, events, reason, err := worker.evaluateMembership(deadline, &fenceMembership{observation: inputs[0]})
	if err != nil || next != nil || len(events) != 0 || reason != "workspace_mismatch" {
		t.Fatalf("a retired fence deadline should clear its membership without events: %v, %v, %s, %v", next, events, reason, err)
	}
}

func routingTestFence(t *testing.T, longitude, radiusMetres float64) gen.Fence {
	t.Helper()
	fence := gen.Fence{Id: uuid.New(), Radius: (*gen.PositiveNumber)(&radiusMetres)}
	var point gen.Point
	point.Type = "Point"
	if err := point.Coordinates.FromGeoJsonPosition2D([]float64{longitude, 0}); err != nil {
		t.Fatal(err)
	}
	if err := fence.Region.FromPoint(point); err != nil {
		t.Fatal(err)
	}
	return fence
}

func routingTestConfig(fence gen.Fence) *locatingConfiguration {
	config := newLocatingConfiguration(7)
	config.geometry = &fenceConfiguration{fences: map[string]gen.Fence{fence.Id.String(): fence}}
	config.geometry.rebuild()
	return config
}

func routingTestEstimate(t *testing.T, asset string, sequence uint64, longitude float64, floor *float64) *streampb.MotionEstimate {
	t.Helper()
	loc := gen.Location{ProviderId: "gps", Source: "source", Floor: floor, Crs: proto.String("EPSG:4326")}
	loc.Position.Type = "Point"
	if err := loc.Position.Coordinates.FromGeoJsonPosition2D([]float64{longitude, 0}); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(loc)
	if err != nil {
		t.Fatal(err)
	}
	return &streampb.MotionEstimate{TrackableId: asset, Sequence: sequence, OriginHubId: "hub", EventId: []byte{byte(sequence)}, LocationJson: payload}
}
