package hub

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/ingest"
)

func TestStreamIngressValidatesWholeBatchAndWaitsForAppend(t *testing.T) {
	t.Parallel()
	now := time.Now()
	service := &Service{now: func() time.Time { return now }, state: NewProcessingState(func() time.Time { return now })}
	world := "EPSG:4326"
	valid := testLocation(t, &world)
	assets := gen.StringIdList{"asset"}
	valid.Trackables = &assets
	invalid := valid
	invalid.ProviderType = "invalid"
	var observed []ingest.Observation
	service.cfg.AppendObservations = func(_ context.Context, batch []ingest.Observation) error {
		observed = batch
		return errors.New("broker unavailable")
	}
	if err := service.ProcessLocations(context.Background(), []gen.Location{valid, invalid}); err == nil || observed != nil {
		t.Fatal("an invalid batch reached the broker")
	}
	err := service.ProcessLocations(context.Background(), []gen.Location{valid})
	var failure *HTTPError
	if !errors.As(err, &failure) || failure.Status != http.StatusServiceUnavailable || len(observed) != 1 {
		t.Fatalf("expected unconfirmed durable acknowledgement, got %v", err)
	}
	batchItem := observed[0]
	if batchItem.Payload.(gen.Location).TimestampGenerated != nil || batchItem.NormalizedLocation.(gen.Location).TimestampGenerated == nil {
		t.Fatal("normalization changed retry identity or discarded default time")
	}
	service.cfg.AppendObservations = func(context.Context, []ingest.Observation) error { return nil }
	if err := service.ProcessLocations(context.Background(), []gen.Location{valid}); err != nil {
		t.Fatal(err)
	}
	if len(service.processingState().ListLatestLocations()) != 0 {
		t.Fatal("ingest projected local state before consuming the committed record")
	}
}

func TestExplicitTrackablePolicyRejectsWholeBatch(t *testing.T) {
	for _, mode := range []string{"direct", "durable"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Now()
			service, trackable := selectionTestService(t, &now, nil)
			service.cfg.ExplicitTrackableProviders = ingest.ExplicitTrackableProviders{"uwb-tag": {}}
			valid := testLocation(t, stringPtrValueRef("EPSG:4326"))
			valid.ProviderId = "uwb-tag"
			valid.Trackables = &gen.StringIdList{trackable.Id.String()}
			missing := valid
			missing.Trackables = nil
			neighbor := valid
			neighbor.ProviderId = "ordinary-provider"
			neighbor.Trackables = nil
			var batches int
			if mode == "durable" {
				service.cfg.AppendObservations = func(context.Context, []ingest.Observation) error {
					batches++
					return nil
				}
			}
			ch, unsubscribe := service.bus.Subscribe(16)
			defer unsubscribe()
			ctx := t.Context()
			for _, err := range []error{
				service.ProcessLocations(ctx, []gen.Location{neighbor, missing}),
				service.ProcessProximities(ctx, []gen.Proximity{
					{ProviderId: neighbor.ProviderId, ProviderType: "uwb", Source: "unresolved"},
					{ProviderId: valid.ProviderId, ProviderType: "uwb", Source: "unresolved"},
				}),
			} {
				var failure *HTTPError
				if !errors.As(err, &failure) || failure.Status != http.StatusBadRequest {
					t.Fatalf("expected whole-batch rejection, got %v", err)
				}
			}
			if batches != 0 || len(service.processingState().ListLatestLocations()) != 0 {
				t.Fatal("rejected batch changed state or reached the appender")
			}
			select {
			case event := <-ch:
				t.Fatalf("rejected batch published %v", event.Kind)
			default:
			}
			if err := service.ProcessLocations(ctx, []gen.Location{valid}); err != nil {
				t.Fatalf("valid observation after rejection: %v", err)
			}
		})
	}
}
