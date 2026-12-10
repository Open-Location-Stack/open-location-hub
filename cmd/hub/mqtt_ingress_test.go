package main

import (
	"context"
	"strings"
	"testing"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/formation-res/open-location-hub/internal/mqtt"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

func TestMQTTRejectsWholePublicationBeforeProcessingIdentityMismatch(t *testing.T) {
	t.Parallel()
	subscriber := mqttObservationSubscriptions{}
	service := &countMQTTObservations{t: t}
	if err := subscribeMQTTObservations(subscriber, service, config.Config{}); err != nil {
		t.Fatal(err)
	}
	location := subscriber[mqtt.TopicLocationPubWildcard()]
	proximity := subscriber[mqtt.TopicProximityWildcard()]
	if location == nil || proximity == nil {
		t.Fatal("dedicated observation subscriptions are missing")
	}
	for _, tt := range []struct {
		handler     mqtt.MessageHandler
		topic, body string
	}{
		{location, mqtt.TopicLocationPub("own"), `[{"provider_id":"own"},{"provider_id":"foreign"}]`},
		{location, mqtt.TopicLocationPub("own"), `[{"provider_id":"own"},null]`},
		{location, mqtt.TopicLocationPub("own/extra"), `{"provider_id":"own/extra"}`},
		{proximity, mqtt.TopicProximity("floor", "own"), `[{"source":"floor","provider_id":"own"},{"source":"other","provider_id":"own"}]`},
		{proximity, mqtt.TopicProximity("floor", "own"), `[{"source":"floor","provider_id":"own"},{"source":"floor","provider_id":"foreign"}]`},
		{proximity, mqtt.TopicProximity("", "own"), `{"source":"","provider_id":"own"}`},
		{proximity, mqtt.TopicProximity("floor", "own/extra"), `{"source":"floor","provider_id":"own/extra"}`},
	} {
		if err := tt.handler(t.Context(), tt.topic, []byte(tt.body)); err == nil {
			t.Fatalf("invalid topic or batch reached processing: %s %s", tt.topic, tt.body)
		}
	}
	if service.locations != 0 || service.proximities != 0 {
		t.Fatal("a valid prefix of a rejected publication was processed")
	}
	if err := location(t.Context(), mqtt.TopicLocationPub("own"), []byte(`{"provider_id":"own"}`)); err != nil {
		t.Fatalf("dedicated location: %v", err)
	}
	if err := proximity(t.Context(), mqtt.TopicProximity("floor", "own"), []byte(`[{"source":"floor","provider_id":"own"},{"source":"floor","provider_id":"own"}]`)); err != nil {
		t.Fatalf("dedicated proximity: %v", err)
	}
	if service.locations != 1 || service.proximities != 2 {
		t.Fatalf("unexpected dedicated observations: %+v", service)
	}
}

func TestScopedMQTTOnlyAcceptsConfiguredTopicsAndWorkspaceAssets(t *testing.T) {
	t.Parallel()
	cfg := config.Config{Auth: config.AuthConfig{ScopeBindingsFile: "bindings.json"}}
	subscriber := mqttObservationSubscriptions{}
	var appended []ingest.Observation
	service, err := hub.NewWithContext(t.Context(), zap.NewNop(), mqttScopedQueries{}, nil, hub.Config{
		AppendObservations: func(_ context.Context, batch []ingest.Observation) error {
			appended = append(appended, batch...)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := subscribeMQTTObservations(subscriber, service, cfg); err != nil || len(subscriber) != 0 {
		t.Fatalf("workspace mode exposed unbound observation subscriptions: %v, %v", subscriber, err)
	}
	cfg.MQTTTrustedLocationProviders = []string{"workspace-a"}
	if err := subscribeMQTTObservations(subscriber, service, cfg); err != nil {
		t.Fatal(err)
	}
	topic := mqtt.TopicLocationPub("workspace-a")
	handler := subscriber[topic]
	if handler == nil || len(subscriber) != 1 {
		t.Fatalf("expected only the configured literal subscription: %v", subscriber)
	}
	const location = `{"provider_id":"workspace-a","provider_type":"uwb","source":"sensor","crs":"EPSG:4326","position":{"type":"Point","coordinates":[13,52]},"workspace_id":"workspace-b"`
	const ownAsset = location + `,"trackables":["00000000-0000-4000-8000-000000000311"]}`
	const foreignAsset = location + `,"trackables":["00000000-0000-4000-8000-000000000322"]}`
	if err := handler(t.Context(), mqtt.TopicLocationPub("workspace-b"), []byte(strings.ReplaceAll(ownAsset, `"provider_id":"workspace-a"`, `"provider_id":"workspace-b"`))); err == nil {
		t.Fatal("a matching publication on an unconfigured actual topic was accepted")
	}
	if err := handler(t.Context(), topic, []byte(location+`}`)); err == nil {
		t.Fatal("workspace ingress accepted an observation without an explicit asset")
	}
	if err := handler(t.Context(), topic, []byte(`[`+ownAsset+`,`+foreignAsset+`]`)); err == nil || len(appended) != 0 {
		t.Fatalf("a foreign asset in a workspace batch reached the writer: %v, %v", appended, err)
	}
	localForeignZone := strings.ReplaceAll(ownAsset, `"crs":"EPSG:4326"`, `"crs":"local"`)
	if err := handler(t.Context(), topic, []byte(localForeignZone)); err == nil || len(appended) != 0 {
		t.Fatalf("a location in an unowned zone reached the writer: %v, %v", appended, err)
	}
	if err := handler(t.Context(), topic, []byte(ownAsset)); err != nil {
		t.Fatalf("owned asset over trusted MQTT topic: %v", err)
	}
	if len(appended) != 1 || appended[0].ProviderID != "workspace-a" || len(appended[0].ResolvedTrackableIDs) != 1 || appended[0].ResolvedTrackableIDs[0] != mqttScopedTrackableID {
		t.Fatalf("unexpected trusted MQTT observation: %+v", appended)
	}
}

type mqttObservationSubscriptions map[string]mqtt.MessageHandler

func (s mqttObservationSubscriptions) Subscribe(topic string, handler mqtt.MessageHandler) error {
	s[topic] = handler
	return nil
}

type countMQTTObservations struct {
	t                      *testing.T
	locations, proximities int
}

func (s *countMQTTObservations) ProcessLocations(ctx context.Context, locations []gen.Location) error {
	if _, ok := auth.PrincipalFromContext(ctx); ok {
		s.t.Fatal("dedicated MQTT unexpectedly assigned a principal")
	}
	s.locations += len(locations)
	return nil
}

func (s *countMQTTObservations) ProcessProximities(_ context.Context, proximities []gen.Proximity) error {
	s.proximities += len(proximities)
	return nil
}

type mqttScopedQueries struct{ sqlcgen.Querier }

const mqttScopedTrackableID = "00000000-0000-4000-8000-000000000311"

func (mqttScopedQueries) GetWorkspaceTrackable(_ context.Context, args sqlcgen.GetWorkspaceTrackableParams) (sqlcgen.Trackable, error) {
	if args.WorkspaceID.String != "workspace-a" || args.ID.String() != mqttScopedTrackableID {
		return sqlcgen.Trackable{}, pgx.ErrNoRows
	}
	return sqlcgen.Trackable{Payload: []byte(`{"id":"` + mqttScopedTrackableID + `","type":"virtual","location_providers":["workspace-a"]}`)}, nil
}

func (mqttScopedQueries) ResolveWorkspaceZoneID(context.Context, sqlcgen.ResolveWorkspaceZoneIDParams) (pgtype.UUID, error) {
	return pgtype.UUID{}, pgx.ErrNoRows
}

func (mqttScopedQueries) ListZones(context.Context) ([]sqlcgen.Zone, error)   { return nil, nil }
func (mqttScopedQueries) ListFences(context.Context) ([]sqlcgen.Fence, error) { return nil, nil }
func (mqttScopedQueries) ListProviders(context.Context) ([]sqlcgen.Provider, error) {
	return nil, nil
}
func (mqttScopedQueries) ListTrackables(context.Context) ([]sqlcgen.Trackable, error) {
	return nil, nil
}
