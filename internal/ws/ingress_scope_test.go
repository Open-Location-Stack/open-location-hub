package ws

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/httpapi/handlers"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

func TestWorkspaceScopeChecksWholeRESTAndWebSocketIngestBatch(t *testing.T) {
	cfg, authenticator, registry, token, operatorToken := ingressScopeAuth(t)
	for _, mode := range []string{"direct", "durable"} {
		t.Run(mode, func(t *testing.T) {
			bus := hub.NewEventBus()
			batches := make(chan []ingest.Observation, 4)
			serviceCfg := hub.Config{
				DedupTTL: time.Minute, LocationTTL: time.Minute,
				ExplicitTrackableProviders: ingest.ExplicitTrackableProviders{"provider-b": {}},
			}
			if mode == "durable" {
				serviceCfg.AppendObservations = func(_ context.Context, batch []ingest.Observation) error {
					batches <- batch
					return nil
				}
			}
			service, err := hub.NewWithContext(t.Context(), zap.NewNop(), emptyIngressMetadata{}, bus, serviceCfg)
			if err != nil {
				t.Fatal(err)
			}
			events, unsubscribe := bus.Subscribe(8)
			defer unsubscribe()
			router := chi.NewRouter()
			router.Use(auth.Middleware(authenticator, cfg, registry, router))
			gen.HandlerFromMux(handlers.New(handlers.Dependencies{Service: service, RequestBodyLimitBytes: 16 * 1024}), router)
			websocketHub := New(zap.NewNop(), service, bus, authenticator, registry, cfg, time.Second, time.Minute, time.Minute, 8, 128, false)
			router.Get("/v2/ws/socket", websocketHub.Handle)
			server := httptest.NewServer(router)
			defer server.Close()
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v2/ws/socket", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()

			own := testLocation(t)
			own.Crs = stringPtr("EPSG:4326")
			own.Trackables = &gen.StringIdList{ingressScopeAssetID}
			foreign := own
			foreign.ProviderId = "provider-b"
			for _, publication := range []struct {
				topic, path string
				body        any
			}{
				{topicLocationUpdates, "/v2/providers/locations", []gen.Location{own, foreign}},
				{topicProximityUpdates, "/v2/providers/proximities", []gen.Proximity{
					{ProviderId: own.ProviderId, ProviderType: "uwb", Source: "unresolved"},
					{ProviderId: foreign.ProviderId, ProviderType: "uwb", Source: "unresolved"},
				}},
			} {
				putIngress(t, router, publication.path, token, publication.body, http.StatusForbidden)
				writeWS(t, client, map[string]any{"event": "message", "topic": publication.topic, "payload": publication.body,
					"params": map[string]any{"token": token, "request_id": publication.topic}})
				if reply := readWS(t, client); reply.Event != "error" || reply.Code == nil || *reply.Code != errUnauthorized ||
					reply.Description == nil || !strings.Contains(*reply.Description, "outside the caller's scope") {
					t.Fatalf("expected %s authorization error, got %+v", publication.topic, reply)
				}
			}
			putIngress(t, router, "/v2/providers/provider-b/location", token, own, http.StatusForbidden)
			putIngress(t, router, "/v2/providers/provider-b/proximity", token, gen.Proximity{ProviderId: own.ProviderId}, http.StatusForbidden)
			if observed, _ := service.ListProviderLocations(t.Context()); len(observed) != 0 || len(batches) != 0 || len(events) != 0 {
				t.Fatal("rejected writes admitted observations, changed state, or published events")
			}

			// The path replaces the body ID before enforcing the caller's provider and trackable policy.
			putIngress(t, router, "/v2/providers/provider-a/location", token, foreign, http.StatusNoContent)
			if mode == "durable" {
				select {
				case batch := <-batches:
					if len(batch) != 1 || batch[0].ProviderID != own.ProviderId {
						t.Fatalf("path provider was not appended: %+v", batch)
					}
				default:
					t.Fatal("path update was not appended")
				}
			} else if observed, _ := service.ListProviderLocations(t.Context()); len(observed) != 1 || observed[0].ProviderId != own.ProviderId {
				t.Fatalf("path provider was not stored: %+v", observed)
			}
			foreign.ProviderId = "provider-c"
			foreign.Trackables = nil
			putIngress(t, router, "/v2/providers/locations", operatorToken, []gen.Location{foreign}, http.StatusNoContent)
		})
	}
}

func putIngress(t *testing.T, handler http.Handler, path, token string, body any, status int) {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+token)
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, req)
	if reply.Code != status {
		t.Fatalf("PUT %s returned %d, want %d: %s", path, reply.Code, status, reply.Body.String())
	}
	if status == http.StatusForbidden && !strings.Contains(reply.Body.String(), "outside the caller's scope") {
		t.Fatalf("PUT %s failed outside the provider scope check: %s", path, reply.Body.String())
	}
}

func ingressScopeAuth(t *testing.T) (config.AuthConfig, auth.Authenticator, *auth.Registry, string, string) {
	t.Helper()
	const issuer = "https://identity.example.com"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	dir := t.TempDir()
	bindingsPath := filepath.Join(dir, "bindings.json")
	permissionsPath := filepath.Join(dir, "permissions.yaml")
	if err := os.WriteFile(bindingsPath, []byte(`[
		{"issuer":"https://identity.example.com","subject":"agent","workspace_id":"provider-a"},
		{"issuer":"https://identity.example.com","subject":"operator","operator":true}
	]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(permissionsPath, []byte(`agent:
  /v2/providers/*: [UPDATE_ANY]
  websocket:
    publish: [location_updates, proximity_updates]
    subscribe: [location_updates, trackable_motions, fence_events, metadata_changes, proximity_updates, collision_events]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.AuthConfig{Enabled: true, Mode: "static", Issuer: issuer, Audience: []string{"hub"}, AllowedAlgs: []string{"RS256"},
		StaticPublicKeys: []string{string(publicKey)}, RolesClaim: "groups", OwnedResourcesClaim: "owned_resources",
		PermissionsFile: permissionsPath, ScopeBindingsFile: bindingsPath, HTTPTimeout: time.Second}
	authenticator, err := auth.NewAuthenticator(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := auth.LoadRegistry(permissionsPath)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(subject string) string {
		t.Helper()
		token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss": issuer, "sub": subject, "aud": "hub", "exp": time.Now().Add(time.Hour).Unix(), "groups": []string{"agent"},
		}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	return cfg, authenticator, registry, sign("agent"), sign("operator")
}

type emptyIngressMetadata struct{ sqlcgen.Querier }

const ingressScopeAssetID = "00000000-0000-4000-8000-000000000311"

func (emptyIngressMetadata) GetWorkspaceTrackable(_ context.Context, arg sqlcgen.GetWorkspaceTrackableParams) (sqlcgen.Trackable, error) {
	if arg.ID.String() != ingressScopeAssetID || arg.WorkspaceID.String != "provider-a" {
		panic("unexpected workspace trackable lookup")
	}
	return sqlcgen.Trackable{Payload: []byte(`{"id":"` + ingressScopeAssetID + `","type":"virtual","location_providers":["provider-a"]}`)}, nil
}

func (emptyIngressMetadata) ResolveWorkspaceZoneID(context.Context, sqlcgen.ResolveWorkspaceZoneIDParams) (pgtype.UUID, error) {
	return pgtype.UUID{}, pgx.ErrNoRows
}

func (emptyIngressMetadata) ListWorkspaceFences(context.Context, pgtype.Text) ([]sqlcgen.Fence, error) {
	return nil, nil
}

func (emptyIngressMetadata) ListZones(context.Context) ([]sqlcgen.Zone, error) { return nil, nil }
func (emptyIngressMetadata) ListProviders(context.Context) ([]sqlcgen.Provider, error) {
	return nil, nil
}
func (emptyIngressMetadata) ListFences(context.Context) ([]sqlcgen.Fence, error) { return nil, nil }
func (emptyIngressMetadata) ListTrackables(context.Context) ([]sqlcgen.Trackable, error) {
	return nil, nil
}
