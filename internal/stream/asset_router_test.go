package stream

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/ingest"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"google.golang.org/protobuf/proto"
)

func TestAssetRoutingKeepsOneKeyAcrossProviders(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_788_000_000, 0)
	first := Observation{
		Kind: Location, ProviderID: "gps", Source: "satellite",
		Payload: map[string]any{"trackables": []string{"forklift", "forklift", "trailer"}},
	}
	second := Observation{
		Kind: Proximity, ProviderID: "rfid", Source: "gate",
		Payload: map[string]any{"source": "gate"}, ResolvedTrackableIDs: []string{"forklift"},
		ResolvedProximityLocation: map[string]any{"source": "zone"},
	}
	_, original, err := encodeObservation(first, "hub", "rest", now)
	if err != nil {
		t.Fatal(err)
	}
	_, later, err := encodeObservation(second, "hub", "mqtt", now)
	if err != nil {
		t.Fatal(err)
	}
	inputs, err := assetRecords(original, "assets", nil)
	if err != nil || len(inputs) != 2 {
		t.Fatalf("expand location: %d inputs, error %v", len(inputs), err)
	}
	additional, err := assetRecords(later, "assets", nil)
	if err != nil || len(additional) != 1 {
		t.Fatalf("expand proximity: %d inputs, error %v", len(additional), err)
	}
	if !bytes.Equal(inputs[0].Key, additional[0].Key) || bytes.Equal(inputs[0].Key, inputs[1].Key) {
		t.Fatal("partition keys do not identify the asset independently of source")
	}
	var event streampb.AssetInput
	if err := proto.Unmarshal(additional[0].Value, &event); err != nil {
		t.Fatal(err)
	}
	if event.GetTrackableId() != "forklift" || event.GetObservation().GetProviderId() != "rfid" ||
		len(event.GetObservation().GetResolvedProximityLocationJson()) == 0 {
		t.Fatalf("proximity input lost its source or association: %s", &event)
	}
	retry, err := assetRecords(later, "assets", nil)
	if err != nil || !bytes.Equal(retry[0].Value, additional[0].Value) {
		t.Fatalf("transaction retry produced different output: %v", err)
	}
}

func TestExplicitTrackableReplayRejectsPreviouslyInferredAssociations(t *testing.T) {
	const asset = "00000000-0000-4000-8000-000000000201"
	const other = "00000000-0000-4000-8000-000000000202"
	policy := ingest.ExplicitTrackableProviders{"workspace": {}}
	for _, tc := range []struct {
		name       string
		explicit   []string
		normalized []string
		accepted   bool
	}{
		{name: "inferred", normalized: []string{asset}},
		{name: "ambiguous", explicit: []string{asset, other}, normalized: []string{asset}},
		{name: "inconsistent", explicit: []string{asset}, normalized: []string{other}},
		{name: "explicit", explicit: []string{asset}, normalized: []string{asset}, accepted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := Observation{
				Kind: Location, ProviderID: "workspace", Source: "shared-source",
				Payload:              map[string]any{"provider_id": "workspace", "trackables": tc.explicit},
				NormalizedLocation:   map[string]any{"provider_id": "workspace", "trackables": tc.normalized},
				ResolvedTrackableIDs: []string{asset},
			}
			_, encoded, err := encodeObservation(observation, "hub", "http", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			inputs, err := assetRecords(encoded, "assets", policy)
			if !tc.accepted {
				if !errors.Is(err, errImplicitTrackable) || len(inputs) != 0 {
					t.Fatalf("expected a policy rejection without derived inputs, got %v, %v", inputs, err)
				}
				return
			}
			if err != nil || len(inputs) != 1 {
				t.Fatalf("expected a single addressed input, got %v, %v", inputs, err)
			}
		})
	}
}
