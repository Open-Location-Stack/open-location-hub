package auth

import (
	"context"
	"slices"

	"github.com/formation-res/open-location-hub/internal/config"
)

type contextKey string

const principalContextKey contextKey = "auth.principal"

// Principal captures the authenticated caller identity and authorization scope.
type Principal struct {
	Subject        string
	Roles          []string
	OwnedResources map[string]map[string]struct{}
	Claims         map[string]any
	scope          Scope
}

// Scope returns the authorization scope assigned by the trusted deployment configuration.
func (p *Principal) Scope() (Scope, bool) {
	return p.scope, p.scope.operator || p.scope.workspaceID != ""
}

// TrustedMQTTWorkspacePrincipal binds an explicitly configured provider to its
// workspace. The caller must receive it only on the exact broker-authorized
// location topic. Other providers have no MQTT principal.
func TrustedMQTTWorkspacePrincipal(cfg config.Config, workspaceID string) *Principal {
	if cfg.Auth.ScopeBindingsFile == "" || workspaceID == "" || !slices.Contains(cfg.MQTTTrustedLocationProviders, workspaceID) {
		return nil
	}
	return &Principal{scope: Scope{workspaceID: workspaceID}}
}

// WithPrincipal stores the authenticated principal on the request context.
func WithPrincipal(ctx context.Context, principal *Principal) context.Context {
	return context.WithValue(ctx, principalContextKey, principal)
}

// PrincipalFromContext returns the authenticated principal stored on the
// context, if one is present.
func PrincipalFromContext(ctx context.Context) (*Principal, bool) {
	principal, ok := ctx.Value(principalContextKey).(*Principal)
	return principal, ok && principal != nil
}
