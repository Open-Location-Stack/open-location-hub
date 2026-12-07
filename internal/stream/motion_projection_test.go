package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"testing"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

func TestMotionProjectionUsesActiveZoneRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := uuid.New()
	initial := newLocatingConfiguration(1)
	initial.geometry = &fenceConfiguration{zones: map[string]gen.Zone{}}
	initial.geometry.rebuild()
	location := gen.Location{ProviderId: "floor-sensor", Source: id.String(), Crs: proto.String("local")}
	location.Position.Type = gen.PointTypePoint
	if err := location.Position.Coordinates.FromGeoJsonPosition2D([]float64{40, 35}); err != nil {
		t.Fatal(err)
	}
	native, err := json.Marshal(location)
	if err != nil {
		t.Fatal(err)
	}
	project := func(config *locatingConfiguration) []float64 {
		t.Helper()
		message := &streampb.MotionEstimate{LocationJson: bytes.Clone(native), ConfigurationRevision: proto.Int64(config.revision)}
		if err := projectMotionEstimate(ctx, message, config.geometry.catalog); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(message.LocationJson, native) || message.GetConfigurationRevision() != config.revision {
			t.Fatal("projection altered the native estimate or its revision")
		}
		return message.Wgs84Position
	}
	update := func(before *locatingConfiguration, longitude float64) *locatingConfiguration {
		t.Helper()
		points := []gen.GroundControlPoint{
			{longitude, 52.51}, {0, 0}, {longitude + .001, 52.51}, {80, 0},
			{longitude + .001, 52.511}, {80, 70}, {longitude, 52.511}, {0, 70},
		}
		payload, err := json.Marshal(map[string]any{"id": id, "payload": gen.Zone{GroundControlPoints: &points}})
		if err != nil {
			t.Fatal(err)
		}
		changes, err := decodeLocatingChanges([]*streampb.ConfigurationRevision_Change{
			{ResourceKind: "zone", Operation: "UPDATE", CurrentJson: payload},
			{ResourceKind: "fence", Operation: "INSERT", CurrentJson: []byte(`{"id":"ignored"}`)},
		}, false)
		if err != nil || len(changes) != 1 {
			t.Fatalf("estimator must follow zone revisions without loading fences: %v %v", changes, err)
		}
		return before.withChanges(before.revision+1, changes)
	}
	if world := project(initial); world != nil {
		t.Fatalf("unconfigured floor acquired a projection: %v", world)
	}
	first := update(initial, 13.43)
	second := update(first, 13.44)
	for _, data := range []struct {
		config *locatingConfiguration
		lon    float64
	}{{second, 13.4405}, {first, 13.4305}} {
		point := project(data.config)
		if len(point) != 2 || math.Abs(point[0]-data.lon) > .00001 || math.Abs(point[1]-52.5105) > .00001 {
			t.Fatalf("revision %d requires a WGS84 position near (%f, 52.5105), got %v", data.config.revision, data.lon, point)
		}
	}
}
