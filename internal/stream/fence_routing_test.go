package stream

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/google/uuid"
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
