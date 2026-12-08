package integration

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/httpapi/handlers"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/storage/postgres"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
	"github.com/testcontainers/testcontainers-go"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
)

func TestWorkspaceProviderREST(t *testing.T) {
	testcontainers.SkipIfProviderIsNotHealthy(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	network, err := tcnetwork.New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	testcontainers.CleanupNetwork(t, network)
	pg, err := startSuitePostgres(ctx, network.Name)
	if pg != nil {
		testcontainers.CleanupContainer(t, pg)
	}
	if err != nil {
		t.Fatal(err)
	}
	runMigrations(t, ctx, pg)
	host, err := pg.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := pg.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := postgres.NewPool(ctx, "postgres://postgres:postgres@"+net.JoinHostPort(host, port.Port())+"/openrtls?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	const issuer = "https://provider-test.example.com"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	bindings := filepath.Join(t.TempDir(), "bindings.json")
	if err := os.WriteFile(bindings, []byte(`[
		{"issuer":"https://provider-test.example.com","subject":"tenant-a","workspace_id":"workspace-a"},
		{"issuer":"https://provider-test.example.com","subject":"tenant-b","workspace_id":"workspace-b"},
		{"issuer":"https://provider-test.example.com","subject":"operator","operator":true}
	]`), 0o600); err != nil {
		t.Fatal(err)
	}
	authConfig := config.AuthConfig{
		Enabled: true, Mode: "static", Issuer: issuer, Audience: []string{"hub"},
		AllowedAlgs: []string{"RS256"}, RolesClaim: "roles", ScopeBindingsFile: bindings,
		StaticPublicKeys:    []string{string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicKey}))},
		HTTPTimeout:         5 * time.Second,
		PermissionsFile:     repoPath(t, "config/auth/permissions.yaml"),
		OwnedResourcesClaim: "owned_resources",
	}
	authn, err := auth.NewAuthenticator(ctx, authConfig)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := auth.LoadRegistry(authConfig.PermissionsFile)
	if err != nil {
		t.Fatal(err)
	}
	service, err := hub.NewWithContext(ctx, nil, sqlcgen.New(pool), hub.NewEventBus(), hub.Config{LocationTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Use(auth.Middleware(authn, authConfig, registry, router))
	gen.HandlerWithOptions(handlers.New(handlers.Dependencies{Service: service, RequestBodyLimitBytes: 32 << 10}), gen.ChiServerOptions{BaseRouter: router})
	tokens := make(map[string]string)
	for _, subject := range []string{"tenant-a", "tenant-b", "operator"} {
		claims := jwt.MapClaims{
			"sub": subject, "iss": issuer, "aud": "hub", "exp": time.Now().Add(time.Hour).Unix(),
			"roles": []string{"admin@example.com"}, "workspace_id": "workspace-b", "operator": true,
		}
		tokens[subject], err = jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
	}
	const (
		providers = "/v2/providers"
		locs      = providers + "/locations"
		a         = providers + "/workspace-a"
		b         = providers + "/workspace-b"
		tenantA   = "tenant-a"
		tenantB   = "tenant-b"
		operator  = "operator"
	)
	call := func(method, path, subject, body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tokens[subject])
		req.Header.Set("Content-Type", "application/json")
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		if r.Code != status {
			t.Fatalf("%s %s as %s returned %d, want %d: %s", method, path, subject, r.Code, status, r.Body)
		}
		return r.Body.Bytes()
	}
	list := func(subject string, want ...string) {
		t.Helper()
		var got []string
		body := call(http.MethodGet, providers, subject, "", http.StatusOK)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("providers for %s: got %v, want %v", subject, got, want)
		}
	}

	call(http.MethodPost, providers, operator, `{"id":"workspace-a","type":"gps","properties":{"workspace_id":"workspace-a"}}`, http.StatusCreated)
	call(http.MethodGet, a, operator, "", http.StatusOK)
	call(http.MethodGet, a, tenantA, "", http.StatusNotFound)
	call(http.MethodPut, a, tenantA, `{"type":"gps","name":"unadopted"}`, http.StatusNotFound)
	call(http.MethodDelete, a, tenantA, "", http.StatusNotFound)
	call(http.MethodPost, providers, tenantA, `{"id":"workspace-a","type":"gps"}`, http.StatusConflict)
	call(http.MethodPost, providers, tenantA, `{"id":"workspace-b","type":"gps"}`, http.StatusForbidden)
	call(http.MethodPost, providers, tenantB, `{"id":"workspace-b","type":"gps"}`, http.StatusCreated)
	list(tenantA)
	list(tenantB, "workspace-b")
	list(operator, "workspace-a", "workspace-b")

	const fix = `{"id":"workspace-b","type":"gps","name":"changed","properties":{"workspace_id":"workspace-b"}}`
	call(http.MethodPut, b, tenantA, fix, http.StatusNotFound)
	call(http.MethodDelete, b, tenantA, "", http.StatusNotFound)
	call(http.MethodGet, b+"/sensors", tenantA, "", http.StatusNotFound)
	call(http.MethodPut, b+"/sensors", tenantA, `{"flag":"foreign"}`, http.StatusNotFound)
	if _, err := pool.Exec(ctx, "UPDATE providers SET workspace_id = id WHERE id = 'workspace-a' AND workspace_id IS NULL"); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPut, a, tenantA, fix, http.StatusNoContent)
	call(http.MethodPut, a+"/sensors", tenantA, `{"flag":"own"}`, http.StatusNoContent)
	call(http.MethodGet, a+"/sensors", tenantA, "", http.StatusOK)
	call(http.MethodGet, a, tenantB, "", http.StatusNotFound)
	list(tenantA, "workspace-a")
	var summary []gen.LocationProvider
	if err := json.Unmarshal(call(http.MethodGet, providers+"/summary", tenantA, "", http.StatusOK), &summary); err != nil {
		t.Fatal(err)
	}
	if len(summary) != 1 || summary[0].Id != "workspace-a" || summary[0].Name == nil || *summary[0].Name != "changed" {
		t.Fatalf("unexpected provider summary: %+v", summary)
	}

	record := func(path, source string) {
		t.Helper()
		call(http.MethodPut, path+"/location", operator, `{"provider_type":"gps","crs":"EPSG:4326","source":"`+source+
			`","position":{"type":"Point","coordinates":[13,52]}}`, http.StatusNoContent)
	}
	record(a, "shared-source")
	record(a, "second-source")
	record(b, "shared-source")
	call(http.MethodGet, a+"/location", tenantA, "", http.StatusOK)
	call(http.MethodGet, b+"/location", tenantA, "", http.StatusNotFound)
	call(http.MethodDelete, b+"/location", tenantA, "", http.StatusNotFound)
	var locations []gen.Location
	if err := json.Unmarshal(call(http.MethodGet, locs, tenantA, "", http.StatusOK), &locations); err != nil {
		t.Fatal(err)
	}
	if len(locations) != 2 || locations[0].ProviderId != "workspace-a" || locations[1].ProviderId != "workspace-a" {
		t.Fatalf("tenant A location collection exposed unexpected providers: %+v", locations)
	}
	call(http.MethodDelete, a+"/location", tenantA, "", http.StatusNoContent)
	call(http.MethodGet, a+"/location", tenantA, "", http.StatusNotFound)
	record(a, "third-source")
	call(http.MethodDelete, locs, tenantA, "", http.StatusNoContent)
	call(http.MethodGet, a+"/location", tenantA, "", http.StatusNotFound)
	call(http.MethodGet, b+"/location", tenantB, "", http.StatusOK)

	const tracks = "/v2/trackables"
	const idA = "00000000-0000-4000-8000-000000000311"
	const idB = "00000000-0000-4000-8000-000000000312"
	trackA, trackB := tracks+"/"+idA, tracks+"/"+idB
	call(http.MethodPost, tracks, tenantA, `{"id":"`+idA+`","type":"virtual","location_providers":["workspace-a"],"properties":{"workspace_id":"workspace-b"}}`, http.StatusCreated)
	call(http.MethodPost, tracks, tenantB, `{"id":"`+idB+`","type":"virtual","location_providers":["workspace-b"]}`, http.StatusCreated)
	call(http.MethodGet, trackA, tenantA, "", http.StatusOK)
	call(http.MethodGet, trackA, tenantB, "", http.StatusNotFound)
	call(http.MethodPut, trackA, tenantA, `{"type":"virtual","location_providers":["workspace-b"]}`, http.StatusForbidden)
	call(http.MethodPut, trackA, tenantB, `{"type":"virtual","location_providers":["workspace-b"]}`, http.StatusNotFound)
	call(http.MethodDelete, trackA, tenantB, "", http.StatusNotFound)
	var trackIDs []string
	if err := json.Unmarshal(call(http.MethodGet, tracks, tenantA, "", http.StatusOK), &trackIDs); err != nil || !slices.Equal(trackIDs, []string{idA}) {
		t.Fatalf("tenant trackable collection returned %v: %v", trackIDs, err)
	}
	location := func(id string) string {
		return `{"provider_type":"gps","crs":"EPSG:4326","source":"shared-source","trackables":["` + id +
			`"],"position":{"type":"Point","coordinates":[13.01,52]}}`
	}
	call(http.MethodPut, a+"/location", tenantA, location(idB), http.StatusForbidden)
	call(http.MethodPut, a+"/location", tenantA, location(idA), http.StatusNoContent)
	call(http.MethodPut, b+"/location", tenantB, location(idB), http.StatusNoContent)
	call(http.MethodGet, trackB+"/motion", tenantA, "", http.StatusNotFound)
	var motions []gen.TrackableMotion
	if err := json.Unmarshal(call(http.MethodGet, tracks+"/motions", tenantA, "", http.StatusOK), &motions); err != nil || len(motions) != 1 || motions[0].Id != idA {
		t.Fatalf("tenant motion collection returned %+v: %v", motions, err)
	}
	call(http.MethodDelete, tracks, tenantA, "", http.StatusNoContent)
	call(http.MethodGet, trackA, tenantA, "", http.StatusNotFound)
	call(http.MethodGet, trackB+"/motion", tenantB, "", http.StatusOK)

	call(http.MethodDelete, providers, tenantA, "", http.StatusNoContent)
	list(tenantA)
	list(operator, "workspace-b")
	call(http.MethodGet, b+"/location", tenantB, "", http.StatusOK)
}
