package auth

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"
)

// Authenticator verifies bearer tokens and returns the resulting principal.
type Authenticator interface {
	Authenticate(ctx context.Context, token string) (*Principal, error)
}

type noneAuthenticator struct{}

func (noneAuthenticator) Authenticate(context.Context, string) (*Principal, error) {
	return &Principal{}, nil
}

type oidcAuthenticator struct {
	cfg  config.AuthConfig
	keys *remoteSigningKeys
}

type signingKeyLookup func(context.Context, *jwt.Token) (any, error)

type staticAuthenticator struct {
	cfg     config.AuthConfig
	parsers []signingKeyLookup
}

type hybridAuthenticator struct {
	authenticators []Authenticator
}

// NewAuthenticator builds the configured authentication strategy.
func NewAuthenticator(ctx context.Context, cfg config.AuthConfig) (Authenticator, error) {
	if cfg.ScopeBindingsFile == "" {
		return newAuthenticator(ctx, cfg)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	bindings, err := loadScopeBindings(cfg.ScopeBindingsFile, cfg.Issuer)
	if err != nil {
		return nil, err
	}
	verifier, err := newAuthenticator(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return scopedAuthenticator{verifier: verifier, bindings: bindings}, nil
}

func newAuthenticator(ctx context.Context, cfg config.AuthConfig) (Authenticator, error) {
	if !cfg.Enabled || cfg.Mode == "none" {
		return noneAuthenticator{}, nil
	}

	switch cfg.Mode {
	case "oidc":
		return newOIDCAuthenticator(ctx, cfg)
	case "static":
		return newStaticAuthenticator(ctx, cfg)
	case "hybrid":
		var authenticators []Authenticator
		if len(cfg.StaticPublicKeys) > 0 {
			s, err := newStaticAuthenticator(ctx, cfg)
			if err != nil {
				return nil, err
			}
			authenticators = append(authenticators, s)
		}
		if cfg.Issuer != "" {
			o, err := newOIDCAuthenticator(ctx, cfg)
			if err != nil {
				return nil, err
			}
			authenticators = append(authenticators, o)
		}
		if len(authenticators) == 0 {
			return nil, errors.New("hybrid mode has no valid authenticator configured")
		}
		return &hybridAuthenticator{authenticators: authenticators}, nil
	default:
		return nil, fmt.Errorf("unsupported auth mode: %s", cfg.Mode)
	}
}

func newOIDCAuthenticator(ctx context.Context, cfg config.AuthConfig) (Authenticator, error) {
	issuer, err := remoteKeyURL(cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("invalid OIDC issuer: %w", err)
	}
	keys := newRemoteSigningKeys(ctx, cfg, "oidc_refresh", func(ctx context.Context, client *http.Client) (string, error) {
		provider, err := oidc.NewProvider(withHTTPClient(ctx, client), cfg.Issuer)
		if err != nil {
			return "", err
		}
		var metadata struct {
			JWKSURI string `json:"jwks_uri"`
		}
		if err := provider.Claims(&metadata); err != nil {
			return "", err
		}
		endpoint, err := remoteKeyURL(metadata.JWKSURI)
		if err != nil {
			return "", err
		}
		if issuer.Scheme == "https" && endpoint.Scheme != "https" {
			return "", errors.New("HTTPS issuer returned an insecure JWKS URL")
		}
		return endpoint.String(), nil
	})
	return &oidcAuthenticator{cfg: cfg, keys: keys}, nil
}

func (a *oidcAuthenticator) Authenticate(ctx context.Context, token string) (*Principal, error) {
	start := time.Now()
	claims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods(cleanStrings(a.cfg.AllowedAlgs)),
		jwt.WithLeeway(a.cfg.ClockSkew),
		jwt.WithExpirationRequired(),
		jwt.WithIssuer(a.cfg.Issuer),
	)
	parsed, err := parser.ParseWithClaims(token, claims, a.keys.keyfunc(ctx))
	if err != nil {
		observability.Global().RecordDependencyEvent(ctx, "auth", "authenticate", "failure")
		return nil, unauthorized("invalid bearer token")
	}
	if !parsed.Valid {
		observability.Global().RecordDependencyEvent(ctx, "auth", "authenticate", "failure")
		return nil, unauthorized("invalid bearer token")
	}
	rawClaims := map[string]any{}
	for k, v := range claims {
		rawClaims[k] = v
	}
	if !audienceAllowed(extractAudience(rawClaims), a.cfg.Audience) {
		observability.Global().RecordDependencyEvent(ctx, "auth", "authenticate", "failure")
		return nil, unauthorized("token audience is not accepted")
	}
	observability.Global().RecordDependencyEvent(ctx, "auth", "authenticate", "success")
	observability.Global().RecordProcessingDuration(observability.WithIngestTransport(ctx, "internal"), "auth_authenticate", "auth", time.Since(start))
	return principalFromClaims(rawClaims, a.cfg), nil
}

func newStaticAuthenticator(ctx context.Context, cfg config.AuthConfig) (Authenticator, error) {
	var local, remote []signingKeyLookup
	for _, raw := range cfg.StaticPublicKeys {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
			endpoint, err := remoteKeyURL(raw)
			if err != nil {
				return nil, err
			}
			keys := newRemoteSigningKeys(ctx, cfg, "static_jwks_refresh", func(context.Context, *http.Client) (string, error) {
				return endpoint.String(), nil
			})
			remote = append(remote, keys.lookup)
			continue
		}
		if _, err := os.Stat(raw); err == nil {
			data, readErr := os.ReadFile(raw)
			if readErr != nil {
				return nil, readErr
			}
			raw = string(data)
		}
		pub, err := parseRSAPublicKey(raw)
		if err != nil {
			return nil, err
		}
		local = append(local, func(context.Context, *jwt.Token) (any, error) {
			return pub, nil
		})
	}
	parsers := append(local, remote...)
	if len(parsers) == 0 {
		return nil, errors.New("no static keys configured")
	}
	return &staticAuthenticator{cfg: cfg, parsers: parsers}, nil
}

func (a *staticAuthenticator) Authenticate(ctx context.Context, token string) (*Principal, error) {
	for _, keyfn := range a.parsers {
		claims := jwt.MapClaims{}
		options := []jwt.ParserOption{
			jwt.WithValidMethods(cleanStrings(a.cfg.AllowedAlgs)),
			jwt.WithLeeway(a.cfg.ClockSkew),
			jwt.WithExpirationRequired(),
		}
		if issuer := strings.TrimSpace(a.cfg.Issuer); issuer != "" {
			options = append(options, jwt.WithIssuer(issuer))
		}
		if aud := audienceOrDefault(a.cfg.Audience); aud != "" {
			options = append(options, jwt.WithAudience(aud))
		}
		parser := jwt.NewParser(options...)
		parsed, err := parser.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) { return keyfn(ctx, t) })
		if err != nil {
			continue
		}
		if !parsed.Valid {
			continue
		}
		rawClaims := map[string]any{}
		for k, v := range claims {
			rawClaims[k] = v
		}
		if !audienceAllowed(extractAudience(rawClaims), a.cfg.Audience) {
			continue
		}
		return principalFromClaims(rawClaims, a.cfg), nil
	}
	return nil, unauthorized("invalid bearer token")
}

func (a *hybridAuthenticator) Authenticate(ctx context.Context, token string) (*Principal, error) {
	for _, authenticator := range a.authenticators {
		principal, err := authenticator.Authenticate(ctx, token)
		if err == nil {
			return principal, nil
		}
	}
	return nil, unauthorized("invalid bearer token")
}

func parseRSAPublicKey(pemText string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("invalid PEM block")
	}
	pk, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		cert, certErr := x509.ParseCertificate(block.Bytes)
		if certErr != nil {
			return nil, err
		}
		if rsaPub, ok := cert.PublicKey.(*rsa.PublicKey); ok {
			return rsaPub, nil
		}
		return nil, errors.New("certificate key is not RSA")
	}
	rsaPub, ok := pk.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("key is not RSA")
	}
	return rsaPub, nil
}

// Middleware authenticates bearer tokens and enforces the configured route
// authorization registry on incoming HTTP requests.
func Middleware(authenticator Authenticator, cfg config.AuthConfig, registry *Registry, routes chi.Routes) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			if !cfg.Enabled || cfg.Mode == "none" || r.URL.Path == "/healthz" || r.URL.Path == "/v2/ws/socket" {
				next.ServeHTTP(w, r)
				return
			}
			if routes != nil {
				rctx := chi.NewRouteContext()
				if !routes.Match(rctx, r.Method, r.URL.Path) {
					next.ServeHTTP(w, r)
					return
				}
			}

			hdr := strings.TrimSpace(r.Header.Get("Authorization"))
			if !strings.HasPrefix(strings.ToLower(hdr), "bearer ") {
				writeAuthError(w, unauthorized("missing bearer token"))
				return
			}
			token := strings.TrimSpace(hdr[len("Bearer "):])
			if token == "" {
				writeAuthError(w, unauthorized("missing bearer token"))
				return
			}

			ctx, cancel := context.WithTimeout(r.Context(), cfg.HTTPTimeout)
			defer cancel()
			principal, err := authenticator.Authenticate(ctx, token)
			if err != nil {
				observability.Global().RecordProcessingDuration(observability.WithIngestTransport(ctx, "http"), "auth_middleware", "auth", time.Since(start))
				writeAuthError(w, err)
				return
			}
			if registry == nil {
				writeAuthError(w, forbidden("authorization registry is not configured"))
				return
			}
			if err := registry.Authorize(r, principal); err != nil {
				observability.Global().RecordProcessingDuration(observability.WithIngestTransport(ctx, "http"), "auth_middleware", "auth", time.Since(start))
				writeAuthError(w, err)
				return
			}
			observability.Global().RecordProcessingDuration(observability.WithIngestTransport(ctx, "http"), "auth_middleware", "auth", time.Since(start))
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
		})
	}
}

func principalFromClaims(claims map[string]any, cfg config.AuthConfig) *Principal {
	return &Principal{
		Subject:        stringClaim(claims["sub"]),
		Roles:          extractStringValues(claims[cfg.RolesClaim]),
		OwnedResources: extractOwnedResources(claims[cfg.OwnedResourcesClaim]),
		Claims:         claims,
	}
}

func extractOwnedResources(v any) map[string]map[string]struct{} {
	if v == nil {
		return nil
	}
	raw, ok := v.(map[string]any)
	if !ok {
		if typed, ok := v.(map[string]interface{}); ok {
			raw = map[string]any(typed)
		} else {
			return nil
		}
	}
	out := make(map[string]map[string]struct{}, len(raw))
	for k, values := range raw {
		normalizedKey := normalizeOwnedKey(k)
		set := make(map[string]struct{})
		for _, item := range extractStringValues(values) {
			set[item] = struct{}{}
		}
		if len(set) > 0 {
			out[normalizedKey] = set
		}
	}
	return out
}

func normalizeOwnedKey(k string) string {
	k = strings.TrimSpace(k)
	if strings.Contains(k, ".") {
		k = k[strings.LastIndex(k, ".")+1:]
	}
	k = strings.ReplaceAll(k, "-", "_")
	if strings.Contains(k, "/") {
		k = k[strings.LastIndex(k, "/")+1:]
	}
	if strings.Contains(k, ":") {
		k = k[strings.LastIndex(k, ":")+1:]
	}
	return strings.ToLower(k)
}

func extractStringValues(v any) []string {
	switch value := v.(type) {
	case nil:
		return nil
	case string:
		fields := strings.Fields(value)
		if len(fields) > 1 {
			return fields
		}
		if value == "" {
			return nil
		}
		return []string{value}
	case []string:
		return append([]string(nil), value...)
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func stringClaim(v any) string {
	s, _ := v.(string)
	return s
}

func extractAudience(claims map[string]any) []string {
	return extractStringValues(claims["aud"])
}

func audienceAllowed(tokenAudience, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, item := range allowed {
		allowedSet[item] = struct{}{}
	}
	for _, item := range tokenAudience {
		if _, ok := allowedSet[item]; ok {
			return true
		}
	}
	return false
}

func audienceOrDefault(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func cleanStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	return out
}

func withHTTPClient(ctx context.Context, client *http.Client) context.Context {
	if client == nil {
		return ctx
	}
	return oidc.ClientContext(ctx, client)
}
