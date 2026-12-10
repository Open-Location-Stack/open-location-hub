package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

func TestStaticAuthenticatorAcceptsToken(t *testing.T) {
	t.Parallel()

	priv, pubPEM := makeKeypair(t)
	cfg := config.AuthConfig{
		Mode:                "static",
		Enabled:             true,
		Issuer:              "issuer",
		Audience:            []string{"open-location-hub"},
		AllowedAlgs:         []string{"RS256"},
		StaticPublicKeys:    []string{pubPEM},
		RolesClaim:          "groups",
		OwnedResourcesClaim: "owned_resources",
	}
	a, err := NewAuthenticator(context.Background(), cfg)
	if err != nil {
		t.Fatalf("new authenticator failed: %v", err)
	}

	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub":    "test",
		"iss":    "issuer",
		"aud":    []string{"open-location-hub"},
		"exp":    time.Now().Add(time.Hour).Unix(),
		"groups": []string{"omlox-api-admin"},
	})
	raw, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign failed: %v", err)
	}

	principal, err := a.Authenticate(context.Background(), raw)
	if err != nil {
		t.Fatalf("authenticate failed: %v", err)
	}
	if principal.Subject != "test" {
		t.Fatalf("unexpected subject %q", principal.Subject)
	}
	if _, ok := principal.Scope(); ok {
		t.Fatal("an unconfigured authenticator attached a scope")
	}
}

func TestOIDCAuthenticatorRecoversFromColdStartAndServesCachedKeysDuringOutage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	privateKey, _ := makeKeypair(t)
	var requests atomic.Int32
	var issuerAvailable atomic.Bool
	var slowDiscovery atomic.Bool
	blockDiscovery := make(chan struct{})
	discoveryStarted := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !issuerAvailable.Load() {
			http.Error(w, "issuer unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			if slowDiscovery.Load() {
				discoveryStarted <- struct{}{}
				<-blockDiscovery
				http.Error(w, "issuer unavailable", http.StatusServiceUnavailable)
				return
			}
			issuer := "http://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer, "jwks_uri": issuer + "/keys"})
		case "/keys":
			writeSigningKeys(t, w, "initial", &privateKey.PublicKey)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer close(blockDiscovery)
	issuer := server.URL
	cfg := config.AuthConfig{Enabled: true, Mode: "oidc", Issuer: issuer, Audience: []string{"hub"}, AllowedAlgs: []string{"RS256"}, HTTPTimeout: time.Second}
	authenticator, err := NewAuthenticator(ctx, cfg)
	if err != nil || requests.Load() != 0 {
		t.Fatalf("startup contacted unavailable issuer: requests=%d error=%v", requests.Load(), err)
	}
	valid := signRemoteToken(t, privateKey, "initial", issuer, "hub", time.Now().Add(time.Hour))
	if _, err := authenticator.Authenticate(ctx, valid); err == nil {
		t.Fatal("accepted a token before obtaining signing keys")
	}
	coldRequestCount := requests.Load()
	if _, err := authenticator.Authenticate(ctx, valid); err == nil || requests.Load() != coldRequestCount {
		t.Fatal("failed refresh should be rate limited")
	}
	issuerAvailable.Store(true)
	keys := authenticator.(*oidcAuthenticator).keys
	keys.mu.Lock()
	keys.nextAttempt = time.Time{}
	keys.mu.Unlock()
	if _, err := authenticator.Authenticate(ctx, valid); err != nil {
		t.Fatalf("existing authenticator did not recover: %v", err)
	}
	wrongAudience := signRemoteToken(t, privateKey, "initial", issuer, "another-service", time.Now().Add(time.Hour))
	expired := signRemoteToken(t, privateKey, "initial", issuer, "hub", time.Now().Add(-time.Hour))
	for _, invalid := range []string{wrongAudience, expired} {
		if _, err := authenticator.Authenticate(ctx, invalid); err == nil {
			t.Fatal("accepted a token that failed claim validation")
		}
	}

	// Simulate an issuer that stalls during refresh after keys were cached.
	slowDiscovery.Store(true)
	keys.mu.Lock()
	keys.refreshAt = time.Time{}
	keys.nextAttempt = time.Time{}
	keys.mu.Unlock()
	if _, err := authenticator.Authenticate(ctx, valid); err != nil {
		t.Fatalf("cached token failed during refresh: %v", err)
	}
	select {
	case <-discoveryStarted:
	case <-time.After(time.Second):
		t.Fatal("refresh did not start")
	}
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	unknown := signRemoteToken(t, privateKey, "unknown", issuer, "hub", time.Now().Add(time.Hour))
	if _, err := authenticator.Authenticate(requestCtx, unknown); err == nil {
		t.Fatal("accepted a token with an unknown key while issuer was unavailable")
	}
	if _, err := authenticator.Authenticate(ctx, valid); err != nil {
		t.Fatalf("cached token failed during issuer outage: %v", err)
	}
}

func TestStaticJWKSRecoversAndHybridAcceptsPEMWithoutNetwork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	privateKey, pemKey := makeKeypair(t)
	var requests atomic.Int32
	var available atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if !available.Load() {
			http.Error(w, "keys unavailable", http.StatusServiceUnavailable)
			return
		}
		writeSigningKeys(t, w, "remote", &privateKey.PublicKey)
	}))
	defer server.Close()
	cfg := config.AuthConfig{Enabled: true, Mode: "hybrid", Issuer: server.URL, Audience: []string{"hub"}, AllowedAlgs: []string{"RS256"}, StaticPublicKeys: []string{server.URL, pemKey}}
	valid := signRemoteToken(t, privateKey, "remote", cfg.Issuer, "hub", time.Now().Add(time.Hour))
	hybrid, err := NewAuthenticator(ctx, cfg)
	if err != nil {
		t.Fatalf("hybrid startup failed: %v", err)
	}
	if _, err := hybrid.Authenticate(ctx, valid); err != nil || requests.Load() != 0 {
		t.Fatalf("hybrid did not use local key first: requests=%d error=%v", requests.Load(), err)
	}
	cfg.Mode = "static"
	cfg.StaticPublicKeys = []string{server.URL}
	remote, err := NewAuthenticator(ctx, cfg)
	if err != nil || requests.Load() != 0 {
		t.Fatalf("static JWKS startup used network: requests=%d error=%v", requests.Load(), err)
	}
	if _, err := remote.Authenticate(ctx, valid); err == nil {
		t.Fatal("static JWKS accepted token without keys")
	}
	available.Store(true)
	time.Sleep(keyRefreshCooldown)
	if _, err := remote.Authenticate(ctx, valid); err != nil {
		t.Fatalf("static JWKS failed after service recovery: %v", err)
	}
}

func signRemoteToken(t *testing.T, key *rsa.PrivateKey, kid, issuer, audience string, expiration time.Time) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": issuer, "sub": "track-publisher", "aud": audience, "exp": expiration.Unix(),
	})
	token.Header["kid"] = kid
	raw, err := token.SignedString(key)
	if err != nil {
		t.Fatalf("sign test token: %v", err)
	}
	return raw
}

func writeSigningKeys(t *testing.T, w http.ResponseWriter, kid string, key *rsa.PublicKey) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
		"kid": kid, "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}}); err != nil {
		t.Errorf("respond with signing keys: %v", err)
	}
}

func TestPrincipalFromClaimsExtractsOwnedResources(t *testing.T) {
	t.Parallel()

	principal := principalFromClaims(map[string]any{
		"sub":    "test",
		"groups": []any{"reader"},
		"owned_resources": map[string]any{
			"provider_ids": []any{"provider-1"},
		},
	}, config.AuthConfig{
		RolesClaim:          "groups",
		OwnedResourcesClaim: "owned_resources",
	})

	if _, ok := principal.OwnedResources["provider_ids"]["provider-1"]; !ok {
		t.Fatal("expected provider ownership claim")
	}
}

func TestMiddlewareSkipsAuthForUnknownPaths(t *testing.T) {
	t.Parallel()

	cfg := config.AuthConfig{Enabled: true, Mode: "static"}
	router := chi.NewRouter()
	router.Use(Middleware(noneAuthenticator{}, cfg, nil, router))
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "missing", http.StatusNotFound)
	})

	req := httptest.NewRequest(http.MethodGet, "/missing", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown route, got %d", rec.Code)
	}
}

func TestMiddlewareStillAuthenticatesKnownPaths(t *testing.T) {
	t.Parallel()

	cfg := config.AuthConfig{Enabled: true, Mode: "static"}
	router := chi.NewRouter()
	router.Use(Middleware(noneAuthenticator{}, cfg, nil, router))
	router.Get("/v2/providers", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/v2/providers", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for known protected route without bearer token, got %d", rec.Code)
	}
}

func makeKeypair(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("keygen failed: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal pub key failed: %v", err)
	}
	pub := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	return priv, string(pub)
}
