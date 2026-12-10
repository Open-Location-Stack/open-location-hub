package auth

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/golang-jwt/jwt/v5"
)

func TestAuthenticatorBindsTrustedScopeAfterJWTVerification(t *testing.T) {
	t.Parallel()
	const issuer = "https://identity.example.com"
	privateKey, publicKey := makeKeypair(t)
	path := writeScopeBindings(t, `[
		{"issuer":"https://identity.example.com","subject":"agent-a","workspace_id":"workspace-a","geometry_revision_reader":true},
		{"issuer":"https://identity.example.com","subject":"writer-a","workspace_id":"workspace-a"},
		{"issuer":"https://identity.example.com","subject":"hub-operator","operator":true}
	]`)
	authenticator, err := NewAuthenticator(t.Context(), config.AuthConfig{
		Enabled: true, Mode: "static", Issuer: issuer, Audience: []string{"hub"},
		AllowedAlgs: []string{"RS256"}, StaticPublicKeys: []string{publicKey},
		PermissionsFile: "permissions.yaml", ScopeBindingsFile: path,
		RolesClaim: "groups", OwnedResourcesClaim: "owned_resources",
	})
	if err != nil {
		t.Fatalf("instantiate authenticator: %v", err)
	}
	for _, tt := range []struct {
		name                     string
		subject                  string
		issuer                   string
		audience                 string
		workspace                string
		operator, revisionReader bool
		status                   int
	}{
		{name: "workspace revision reader", subject: "agent-a", issuer: issuer, workspace: "workspace-a", revisionReader: true},
		{name: "workspace writer", subject: "writer-a", issuer: issuer, workspace: "workspace-a"},
		{name: "operator", subject: "hub-operator", issuer: issuer, operator: true},
		{name: "unknown", subject: "agent-b", issuer: issuer, status: http.StatusForbidden},
		{name: "missing subject", issuer: issuer, status: http.StatusForbidden},
		{name: "subject is exact", subject: "agent-a ", issuer: issuer, status: http.StatusForbidden},
		{name: "wrong issuer", subject: "agent-a", issuer: "https://other.example.com", status: http.StatusUnauthorized},
		{name: "wrong audience", subject: "agent-a", issuer: issuer, audience: "another-service", status: http.StatusUnauthorized},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claims := jwt.MapClaims{
				"iss": tt.issuer, "aud": "hub", "exp": time.Now().Add(time.Hour).Unix(),
				"groups": []string{"agent"}, "workspace_id": "workspace-b",
				"provider_id": "provider-b", "operator": true, "geometry_revision_reader": true,
			}
			if tt.subject != "" {
				claims["sub"] = tt.subject
			}
			if tt.audience != "" {
				claims["aud"] = tt.audience
			}
			token, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(privateKey)
			if err != nil {
				t.Fatalf("sign token: %v", err)
			}
			principal, err := authenticator.Authenticate(t.Context(), token)
			if tt.status != 0 {
				var authErr *authError
				if principal != nil || !errors.As(err, &authErr) || authErr.Status() != tt.status {
					t.Fatalf("expected auth status %d, got %v", tt.status, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("authenticate: %v", err)
			}
			principal.Claims["workspace_id"] = "workspace-c"
			scope, ok := principal.Scope()
			if !ok || scope.WorkspaceID() != tt.workspace || scope.ProviderID() != tt.workspace || scope.IsOperator() != tt.operator {
				t.Fatalf("unexpected scope: %+v, bound=%v", scope, ok)
			}
			if scope.CanReadGeometryRevisions() != tt.revisionReader {
				t.Fatal("revision grant did not come from the trusted scope binding")
			}
			if !slices.Equal(principal.Roles, []string{"agent"}) {
				t.Fatalf("unexpected roles: %v", principal.Roles)
			}
			if !tt.revisionReader {
				return
			}
			request, err := http.NewRequest(http.MethodGet, geometryConfigurationRevisionsPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			read := map[Permission]struct{}{ReadAny: {}}
			registry := &Registry{roles: map[string]rolePolicy{"agent": {Routes: []Rule{{Pattern: "/v2/*", Permissions: read}}}}}
			if err := registry.Authorize(request, principal); err == nil {
				t.Fatal("wildcard role authorized geometry commit readback")
			}
			registry.roles["agent"] = rolePolicy{Routes: []Rule{{Pattern: geometryConfigurationRevisionsPath, Permissions: read}}}
			if err := registry.Authorize(request, principal); err != nil {
				t.Fatalf("explicit route grant rejected: %v", err)
			}
		})
	}
}

func TestScopeBindingsRejectInvalidFiles(t *testing.T) {
	t.Parallel()
	const issuer = "https://identity.example.com"
	const workspace = `{"issuer":"https://identity.example.com","subject":"agent-a","workspace_id":"workspace-a"}`
	for _, tt := range []struct{ name, manifest, want string }{
		{"empty", `[]`, "at least one binding"},
		{"trailing value", `[` + workspace + `] {}`, "single JSON array"},
		{"duplicate identity", `[` + workspace + `,` + workspace + `]`, "repeats an issuer and subject"},
		{"unknown key", `[{"provider_id":"provider-a"}]`, "JSON array"},
		{"duplicate key", `[{"issuer":"https://identity.example.com","subject":"agent-a","operator":false,"operator":true}]`, "unique field names"},
		{"case variant key", `[{"Issuer":"https://identity.example.com","subject":"agent-a","operator":true}]`, "exact, unique field names"},
		{"issuer outside trust", `[{"issuer":"https://other.example.com","subject":"agent-a","operator":true}]`, "requires AUTH_ISSUER"},
		{"ambiguous operator", `[{"issuer":"https://identity.example.com","subject":"agent-a","workspace_id":"workspace-a","operator":true}]`, "requires a workspace_id or operator"},
		{"operator revision reader", `[{"issuer":"https://identity.example.com","subject":"agent-a","operator":true,"geometry_revision_reader":true}]`, "geometry_revision_reader requires a workspace_id"},
		{"empty scope", `[{"issuer":"https://identity.example.com","subject":"agent-a"}]`, "requires a workspace_id or operator"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeScopeBindings(t, tt.manifest)
			if _, err := loadScopeBindings(path, issuer); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected an error containing %q, got %v", tt.want, err)
			}
		})
	}
	if _, err := loadScopeBindings(filepath.Join(t.TempDir(), "missing.json"), issuer); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected missing file error, got %v", err)
	}
}

func writeScopeBindings(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bindings.json")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write bindings: %v", err)
	}
	return path
}
