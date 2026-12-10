package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
)

func TestWorkspaceWebSocketDeliversOnlyVerifiedCollisionPairs(t *testing.T) {
	t.Parallel()
	cfg, authenticator, registry, token, operatorToken := ingressScopeAuth(t)
	first, second, foreign := uuid.MustParse(ingressScopeAssetID), uuid.New(), uuid.New()
	service, err := hub.NewWithContext(t.Context(), zap.NewNop(), liveCollisionQueries{second: second}, nil, hub.Config{})
	if err != nil {
		t.Fatal(err)
	}
	h := New(zap.NewNop(), service, nil, authenticator, registry, cfg, time.Second, time.Minute, time.Minute, 16, 16, true)
	server := httptest.NewServer(http.HandlerFunc(h.Handle))
	defer server.Close()
	subscribe := func(token, object string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		writeWS(t, conn, map[string]any{"event": "subscribe", "topic": topicCollisionEvents, "params": map[string]any{
			"token": token, "object_id_1": object,
		}})
		if ack := readWS(t, conn); ack.Event != "subscribed" {
			t.Fatalf("collision subscription rejected: %+v", ack)
		}
		return conn
	}
	bound := subscribe(token, first.String())
	operator := subscribe(operatorToken, "")
	event := func(workspace, provider string, right uuid.UUID) hub.Event {
		return hub.Event{Kind: hub.EventCollisionEvent, Scope: hub.ScopeEPSG4326, ProviderID: provider, Payload: hub.CollisionEnvelope{
			WorkspaceID: workspace,
			Event: gen.CollisionEvent{
				Id: uuid.New(), CollisionType: gen.CollisionStart, Collisions: []gen.Collision{{Id: first}, {Id: right}},
			},
		}}
	}
	owned := event("provider-a", "provider-a", second)
	legacy := event("", "provider-a", second)
	h.broadcastBatch([]hub.Event{
		legacy,
		event("provider-b", "provider-b", second),
		event("provider-a", "provider-a", foreign),
		owned,
	})
	read := func(conn *websocket.Conn) []gen.CollisionEvent {
		t.Helper()
		msg := readWS(t, conn)
		var payload []gen.CollisionEvent
		if err := json.Unmarshal(msg.Payload, &payload); err != nil || msg.Topic != topicCollisionEvents || msg.Event != "message" {
			t.Fatalf("unexpected collision message: %+v (%v)", msg, err)
		}
		if strings.Contains(string(msg.Payload), "workspace") {
			t.Fatalf("private owner was included on the wire: %s", msg.Payload)
		}
		return payload
	}
	if events := read(bound); len(events) != 1 || events[0].Id != owned.Payload.(hub.CollisionEnvelope).Event.Id {
		t.Fatalf("workspace received events outside its verified pair: %+v", events)
	}
	if events := read(operator); len(events) != 4 || events[0].Id != legacy.Payload.(hub.CollisionEnvelope).Event.Id {
		t.Fatalf("operator lost visibility of an ordinary legacy event: %+v", events)
	}
}

type liveCollisionQueries struct {
	liveWorkspaceQueries
	second uuid.UUID
}

func (q liveCollisionQueries) GetWorkspaceTrackable(ctx context.Context, args sqlcgen.GetWorkspaceTrackableParams) (sqlcgen.Trackable, error) {
	if args.ID.String() == q.second.String() && args.WorkspaceID.String == "provider-a" {
		return sqlcgen.Trackable{Payload: []byte(`{"id":"` + q.second.String() + `","type":"virtual"}`)}, nil
	}
	return q.liveWorkspaceQueries.GetWorkspaceTrackable(ctx, args)
}
