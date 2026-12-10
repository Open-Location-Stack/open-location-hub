package stream

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
)

func TestCollisionDeliveryValidatesCommittedWorkspaceAndParticipants(t *testing.T) {
	t.Parallel()
	at := time.Unix(1700000000, 0).UTC()
	bus := hub.NewEventBus()
	events, unsubscribe := bus.Subscribe(8)
	defer unsubscribe()
	service, err := hub.NewWithContext(t.Context(), nil, emptyCollisionDeliveryMetadata{}, bus, hub.Config{HubID: "hub"})
	if err != nil {
		t.Fatal(err)
	}
	delivery := &Delivery{hubID: "hub"}
	left := pairSample(t, "1c97b198-172a-4154-899a-e3502d24d605", 1, 0, at)
	right := pairSample(t, "27cf029a-2888-42c2-9126-647ba9e6cd11", 1, 0, at)
	setProvider := func(sample *streampb.CollisionSample, provider string) {
		t.Helper()
		var loc gen.Location
		if err := json.Unmarshal(sample.LocationJson, &loc); err != nil {
			t.Fatal(err)
		}
		loc.ProviderId = provider
		value, err := json.Marshal(loc)
		if err != nil {
			t.Fatal(err)
		}
		sample.LocationJson = value
	}
	transition := func() *streampb.CollisionTransition {
		t.Helper()
		_, events, _, err := evaluateCollisionPair(pairInput(left, right, right.TrackableId), nil, at)
		requireCollisionTransition(t, events, err, gen.CollisionStart, at, right.TrackableId)
		return events[0]
	}
	deliver := func(event *streampb.CollisionTransition) error {
		t.Helper()
		value, err := proto.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		return delivery.deliverCollision(service, &kgo.Record{Key: collisionPairKey(event.Left, event.Right), Value: value})
	}
	assertDelivered := func(workspace, provider string) {
		t.Helper()
		if err := deliver(transition()); err != nil {
			t.Fatal(err)
		}
		select {
		case item := <-events:
			payload, ok := item.Payload.(hub.CollisionEnvelope)
			if !ok || payload.WorkspaceID != workspace || item.ProviderID != provider || item.TrackableID != right.TrackableId {
				t.Fatalf("unexpected collision envelope: %+v", item)
			}
		case <-time.After(time.Second):
			t.Fatal("gateway did not publish the valid collision")
		}
	}
	assertDelivered("", "gps")
	left.WorkspaceId, right.WorkspaceId = "workspace-a", "workspace-a"
	setProvider(left, "workspace-a")
	setProvider(right, "workspace-a")
	assertDelivered("workspace-a", "workspace-a")

	mixed := proto.CloneOf(transition())
	mixed.Right.WorkspaceId = "workspace-b"
	if err := deliver(mixed); err == nil {
		t.Fatal("gateway accepted a mixed-workspace pair")
	}
	wrongProvider := proto.CloneOf(transition())
	setProvider(wrongProvider.Left, "workspace-b")
	if err := deliver(wrongProvider); err == nil {
		t.Fatal("gateway accepted a location from the wrong provider")
	}
	wrongParticipant := proto.CloneOf(transition())
	var event gen.CollisionEvent
	if err := json.Unmarshal(wrongParticipant.CollisionEventJson, &event); err != nil {
		t.Fatal(err)
	}
	event.Collisions[1].Id = uuid.New()
	wrongParticipant.CollisionEventJson, err = json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	if err := deliver(wrongParticipant); err == nil {
		t.Fatal("gateway accepted a participant outside the committed pair")
	}
	select {
	case unexpected := <-events:
		t.Fatalf("invalid collision reached the event bus: %+v", unexpected)
	default:
	}
}

type emptyCollisionDeliveryMetadata struct{ sqlcgen.Querier }

func (emptyCollisionDeliveryMetadata) ListZones(context.Context) ([]sqlcgen.Zone, error) {
	return nil, nil
}
func (emptyCollisionDeliveryMetadata) ListProviders(context.Context) ([]sqlcgen.Provider, error) {
	return nil, nil
}
func (emptyCollisionDeliveryMetadata) ListTrackables(context.Context) ([]sqlcgen.Trackable, error) {
	return nil, nil
}
func (emptyCollisionDeliveryMetadata) ListFences(context.Context) ([]sqlcgen.Fence, error) {
	return nil, nil
}
