package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

func TestWorkspaceWebSocketRejectsForeignFiltersAndDeliversOnlyOwnedEvents(t *testing.T) {
	t.Parallel()
	cfg, authenticator, registry, token, operatorToken := ingressScopeAuth(t)
	ownZone, ownFence, foreignID := uuid.New(), uuid.New(), uuid.New()
	operatorZone, legacyZone := uuid.New(), uuid.New()
	bus := hub.NewEventBus()
	events, unsubscribe := bus.Subscribe(8)
	defer unsubscribe()
	service, err := hub.NewWithContext(t.Context(), zap.NewNop(), liveWorkspaceQueries{
		zone: ownZone, fence: ownFence, operatorZone: operatorZone, foreignZone: foreignID, legacyZone: legacyZone,
	}, bus, hub.Config{})
	if err != nil {
		t.Fatal(err)
	}
	h := New(zap.NewNop(), service, nil, authenticator, registry, cfg, time.Second, time.Minute, time.Minute, 16, 16, true)
	server := httptest.NewServer(http.HandlerFunc(h.Handle))
	defer server.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	subscribe := func(token, topic string, params map[string]any) wrapper {
		t.Helper()
		params["token"] = token
		writeWS(t, client, map[string]any{"event": "subscribe", "topic": topic, "params": params})
		return readWS(t, client)
	}
	for _, test := range []struct {
		topic, filter string
		value         any
	}{
		{topicLocationUpdates, "provider_id", "provider-b"},
		{topicLocationUpdates, "source", "other-floor"},
		{topicLocationUpdates, "zone_id", foreignID.String()},
		{topicTrackableMotions, "id", foreignID.String()},
		{topicFenceEvents, "fence_id", foreignID.String()},
		{topicMetadataChanges, "id", foreignID.String()},
		{topicCollisionEvents, "object_id_1", ingressScopeAssetID},
	} {
		if ack := subscribe(token, test.topic, map[string]any{test.filter: test.value}); ack.Event != "error" || ack.Code == nil || *ack.Code != errUnauthorized {
			t.Fatalf("accepted foreign filter %s/%s: %+v", test.topic, test.filter, ack)
		}
	}
	topics := []string{topicLocationUpdates, topicTrackableMotions, topicFenceEvents, topicMetadataChanges, topicProximityUpdates}
	var workspaceMetadataID int
	for _, topic := range topics {
		ack := subscribe(token, topic, map[string]any{})
		if ack.Event != "subscribed" || ack.SubscriptionID == nil {
			t.Fatalf("subscribe to %s: %+v", topic, ack)
		}
		if topic == topicMetadataChanges {
			workspaceMetadataID = *ack.SubscriptionID
		}
	}
	location := testLocation(t)
	location.Crs = stringPtr("EPSG:4326")
	wrongProvider := location
	wrongProvider.ProviderId = "provider-b"
	wrongTrackable := location
	wrongTrackable.Trackables = &gen.StringIdList{foreignID.String()}
	unknownSource := location
	unknownSource.Crs, unknownSource.Source = stringPtr("local"), "other-floor"
	ownMotion := gen.TrackableMotion{Id: ingressScopeAssetID, Location: location}
	foreignMotion := gen.TrackableMotion{Id: foreignID.String(), Location: location}
	fenceEvent := gen.FenceEvent{FenceId: ownFence, TrackableId: stringPtr(ingressScopeAssetID), ProviderId: &location.ProviderId}
	wrongFence := fenceEvent
	wrongFence.FenceId = foreignID
	h.broadcastBatch([]hub.Event{
		{Kind: hub.EventLocation, Scope: hub.ScopeEPSG4326, Payload: hub.LocationEnvelope{Location: wrongProvider}},
		{Kind: hub.EventLocation, Scope: hub.ScopeEPSG4326, Payload: hub.LocationEnvelope{Location: wrongTrackable}},
		{Kind: hub.EventLocation, Scope: hub.ScopeEPSG4326, Payload: hub.LocationEnvelope{Location: unknownSource}},
		{Kind: hub.EventLocation, Scope: hub.ScopeEPSG4326, Payload: hub.LocationEnvelope{Location: location}},
		{Kind: hub.EventTrackableMotion, Scope: hub.ScopeEPSG4326, Payload: hub.TrackableMotionEnvelope{Motion: foreignMotion}},
		{Kind: hub.EventTrackableMotion, Scope: hub.ScopeEPSG4326, Payload: hub.TrackableMotionEnvelope{Motion: ownMotion}},
		{Kind: hub.EventFenceEvent, Payload: hub.FenceEventEnvelope{Event: wrongFence, Fence: gen.Fence{Id: foreignID}}},
		{Kind: hub.EventFenceEvent, Payload: hub.FenceEventEnvelope{Event: fenceEvent, Fence: gen.Fence{Id: ownFence}}},
		{Kind: hub.EventMetadataChange, Payload: hub.MetadataChange{ID: foreignID.String(), Type: "zone", Operation: "update"}},
		{Kind: hub.EventMetadataChange, Payload: hub.MetadataChange{ID: ownZone.String(), Type: "zone", Operation: "delete"}},
		{Kind: hub.EventMetadataChange, Payload: hub.MetadataChange{ID: ownZone.String(), Type: "zone", Operation: "update"}},
		{Kind: hub.EventProximity, Payload: hub.ProximityEnvelope{Proximity: gen.Proximity{ProviderId: "provider-b", Source: "other-floor"}}},
		{Kind: hub.EventProximity, Payload: hub.ProximityEnvelope{Proximity: gen.Proximity{ProviderId: "provider-a", Source: "own-floor"}}},
	})
	seen := map[string]bool{}
	for range topics {
		msg := readWS(t, client)
		var payload []json.RawMessage
		if err := json.Unmarshal(msg.Payload, &payload); err != nil || len(payload) != 1 || seen[msg.Topic] || msg.Event != "message" {
			t.Fatalf("expected one owned event on %s, got %s (%v)", msg.Topic, msg.Payload, err)
		}
		if raw := string(msg.Payload); strings.Contains(raw, foreignID.String()) || strings.Contains(raw, "provider-b") || strings.Contains(raw, `"delete"`) || strings.Contains(raw, "other-floor") {
			t.Fatalf("foreign or unstamped event reached %s: %s", msg.Topic, msg.Payload)
		}
		seen[msg.Topic] = true
	}

	ack := subscribe(operatorToken, topicMetadataChanges, map[string]any{"id": foreignID.String()})
	if ack.Event != "subscribed" || ack.SubscriptionID == nil {
		t.Fatalf("operator capability was narrowed: %+v", ack)
	}
	var deleted []hub.Event
	for _, removal := range []struct {
		id    uuid.UUID
		token string
	}{
		{ownZone, token}, {operatorZone, operatorToken}, {foreignID, operatorToken}, {legacyZone, operatorToken},
	} {
		principal, err := authenticator.Authenticate(t.Context(), removal.token)
		if err != nil {
			t.Fatal(err)
		}
		if err := service.DeleteZone(auth.WithPrincipal(t.Context(), principal), removal.id); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-events:
			deleted = append(deleted, event)
		case <-time.After(time.Second):
			t.Fatalf("missing delete event for %s", removal.id)
		}
	}
	h.broadcastBatch(deleted)
	for range 2 {
		msg := readWS(t, client)
		if msg.Topic != topicMetadataChanges || msg.SubscriptionID == nil {
			t.Fatalf("unexpected delete notification: %+v", msg)
		}
		raw := string(msg.Payload)
		if strings.Contains(raw, "provider-a") || strings.Contains(raw, "provider-b") || !strings.Contains(raw, `"delete"`) {
			t.Fatalf("missing delete or internal owner leaked: %s", raw)
		}
		switch *msg.SubscriptionID {
		case workspaceMetadataID:
			if !strings.Contains(raw, ownZone.String()) || !strings.Contains(raw, operatorZone.String()) ||
				strings.Contains(raw, foreignID.String()) || strings.Contains(raw, legacyZone.String()) {
				t.Fatalf("workspace received the wrong deletes: %s", raw)
			}
		case *ack.SubscriptionID:
			if !strings.Contains(raw, foreignID.String()) {
				t.Fatalf("operator did not receive foreign metadata delete: %s", raw)
			}
		default:
			t.Fatalf("unexpected subscription: %d", *msg.SubscriptionID)
		}
	}
}

func TestWorkspaceSubscriptionLifetimeAppliesToPendingFrames(t *testing.T) {
	t.Parallel()
	_, authenticator, _, token, _ := ingressScopeAuth(t)
	principal, err := authenticator.Authenticate(t.Context(), token)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := bindSubscription(principal)
	if err != nil || scope == nil || scope.provider != "provider-a" {
		t.Fatalf("unexpected bound subscription: %+v, %v", scope, err)
	}
	wireExpiry, ok := principal.Claims["exp"].(float64)
	if !ok || scope.expiresAt.Unix() != int64(wireExpiry) {
		t.Fatalf("subscription deadline differs from verified expiry: %v", scope.expiresAt)
	}
	conn := &connection{hub: &Hub{outboundBuffer: 1}, send: make(chan outboundFrame, 1), pending: map[string]outboundFrame{}, done: make(chan struct{})}
	conn.send <- outboundFrame{}
	id := 1
	conn.queueWrapper(wrapper{Event: "message", Topic: topicLocationUpdates, SubscriptionID: &id, Payload: json.RawMessage(`[]`)}, scope.expiresAt)
	if len(conn.pending) != 1 {
		t.Fatal("expected scoped frame to coalesce")
	}
	for key, frame := range conn.pending {
		if !frame.expiresAt.Equal(scope.expiresAt) || !frame.expired(scope.expiresAt) {
			t.Fatalf("pending frame lost the exact subscription deadline: %+v", frame)
		}
		frame.expiresAt = time.Now().Add(-time.Second)
		conn.pending[key] = frame
	}
	<-conn.send
	conn.flushPending()
	if len(conn.pending) != 0 || len(conn.send) != 0 {
		t.Fatal("expired scoped frame left the pending queue")
	}
}

type liveWorkspaceQueries struct {
	emptyIngressMetadata
	zone, fence, operatorZone, foreignZone, legacyZone uuid.UUID
}

func (q liveWorkspaceQueries) DeleteWorkspaceZone(_ context.Context, args sqlcgen.DeleteWorkspaceZoneParams) (pgtype.Text, error) {
	if uuid.UUID(args.ID.Bytes) != q.zone || args.WorkspaceID.String != "provider-a" {
		return pgtype.Text{}, pgx.ErrNoRows
	}
	return pgtype.Text{String: "provider-a", Valid: true}, nil
}

func (q liveWorkspaceQueries) DeleteZone(_ context.Context, id pgtype.UUID) (pgtype.Text, error) {
	switch uuid.UUID(id.Bytes) {
	case q.operatorZone:
		return pgtype.Text{String: "provider-a", Valid: true}, nil
	case q.foreignZone:
		return pgtype.Text{String: "provider-b", Valid: true}, nil
	case q.legacyZone:
		return pgtype.Text{}, nil
	default:
		return pgtype.Text{}, pgx.ErrNoRows
	}
}

func (q liveWorkspaceQueries) GetWorkspaceProvider(_ context.Context, id string) (sqlcgen.Provider, error) {
	if id != "provider-a" {
		return sqlcgen.Provider{}, pgx.ErrNoRows
	}
	return sqlcgen.Provider{ID: id, Payload: []byte(`{"id":"provider-a","type":"uwb"}`)}, nil
}

func (q liveWorkspaceQueries) GetWorkspaceTrackable(ctx context.Context, args sqlcgen.GetWorkspaceTrackableParams) (sqlcgen.Trackable, error) {
	if args.ID.String() != ingressScopeAssetID || args.WorkspaceID.String != "provider-a" {
		return sqlcgen.Trackable{}, pgx.ErrNoRows
	}
	return q.emptyIngressMetadata.GetWorkspaceTrackable(ctx, args)
}

func (q liveWorkspaceQueries) GetWorkspaceZone(_ context.Context, args sqlcgen.GetWorkspaceZoneParams) (sqlcgen.Zone, error) {
	if uuid.UUID(args.ID.Bytes) != q.zone || args.WorkspaceID.String != "provider-a" {
		return sqlcgen.Zone{}, pgx.ErrNoRows
	}
	payload, _ := json.Marshal(gen.Zone{Id: q.zone})
	return sqlcgen.Zone{Payload: payload}, nil
}

func (q liveWorkspaceQueries) GetWorkspaceFence(_ context.Context, args sqlcgen.GetWorkspaceFenceParams) (sqlcgen.Fence, error) {
	if uuid.UUID(args.ID.Bytes) != q.fence || args.WorkspaceID.String != "provider-a" {
		return sqlcgen.Fence{}, pgx.ErrNoRows
	}
	return sqlcgen.Fence{Payload: []byte(`{}`)}, nil
}

func (q liveWorkspaceQueries) ResolveWorkspaceZoneID(_ context.Context, args sqlcgen.ResolveWorkspaceZoneIDParams) (pgtype.UUID, error) {
	if args.WorkspaceID.String != "provider-a" || args.Reference.String != "own-floor" {
		return pgtype.UUID{}, pgx.ErrNoRows
	}
	return pgtype.UUID{Bytes: q.zone, Valid: true}, nil
}
