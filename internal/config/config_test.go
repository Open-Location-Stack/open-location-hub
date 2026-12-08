package config

import (
	"slices"
	"testing"
	"time"
)

func TestTrustedMQTTProvidersRequireExactWorkspaceBindings(t *testing.T) {
	t.Parallel()
	for _, list := range []string{"workspace-a, workspace-b", "+", "#", "workspace/a", "a\x00b", "workspace-a,", "workspace-a,workspace-a"} {
		t.Run(list, func(t *testing.T) {
			settings := map[string]string{
				"AUTH_MODE":                       "static",
				"AUTH_STATIC_PUBLIC_KEYS":         "key",
				"AUTH_SCOPE_BINDINGS_FILE":        "bindings.json",
				"AUTH_ISSUER":                     "https://identity.example.com",
				"MQTT_TRUSTED_LOCATION_PROVIDERS": list,
			}
			cfg, err := configFromMap(settings)
			if list == "workspace-a, workspace-b" {
				if err != nil || !slices.Equal(cfg.MQTTTrustedLocationProviders, []string{"workspace-a", "workspace-b"}) {
					t.Fatalf("expected the configured MQTT providers: %v, %v", cfg.MQTTTrustedLocationProviders, err)
				}
				delete(settings, "AUTH_SCOPE_BINDINGS_FILE")
				_, err = configFromMap(settings)
			}
			if err == nil {
				t.Fatal("accepted unsafe MQTT provider configuration")
			}
		})
	}
}

func configFromMap(values map[string]string) (Config, error) {
	return fromLookupEnv(func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	})
}

func TestDefaults(t *testing.T) {
	t.Parallel()

	cfg, err := configFromMap(map[string]string{
		"AUTH_MODE": "none",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HTTPListenAddr != ":8080" {
		t.Fatalf("unexpected listen addr: %s", cfg.HTTPListenAddr)
	}
	if cfg.HTTPRequestBodyLimitBytes != 4*1024*1024 {
		t.Fatalf("unexpected request body limit: %d", cfg.HTTPRequestBodyLimitBytes)
	}
	if cfg.Auth.PermissionsFile != "config/auth/permissions.yaml" {
		t.Fatalf("unexpected permissions file: %s", cfg.Auth.PermissionsFile)
	}
	if cfg.Auth.RolesClaim != "groups" {
		t.Fatalf("unexpected roles claim: %s", cfg.Auth.RolesClaim)
	}
	if cfg.Auth.OwnedResourcesClaim != "owned_resources" {
		t.Fatalf("unexpected owned resources claim: %s", cfg.Auth.OwnedResourcesClaim)
	}
	if cfg.StateLocationTTL <= 0 || cfg.StateProximityTTL <= 0 || cfg.StateDedupTTL <= 0 {
		t.Fatal("expected positive transient state TTL defaults")
	}
	if cfg.RPCTimeout <= 0 {
		t.Fatal("expected positive rpc timeout")
	}
	if cfg.WebSocketWriteTimeout <= 0 || cfg.WebSocketReadTimeout <= 0 || cfg.WebSocketPingInterval <= 0 || cfg.WebSocketOutboundBuffer <= 0 {
		t.Fatal("expected positive websocket settings")
	}
	if cfg.EventBusSubscriberBuffer <= 0 || cfg.NativeLocationBuffer <= 0 {
		t.Fatal("expected positive async buffer settings")
	}
	if cfg.DerivedLocationBuffer <= 0 {
		t.Fatal("expected positive derived location buffer")
	}
	if cfg.PPROFEnabled {
		t.Fatal("expected pprof to default to disabled")
	}
	if cfg.PPROFMutexProfileFraction != 0 || cfg.PPROFBlockProfileRate != 0 {
		t.Fatal("expected profiling rates to default to zero")
	}
	if cfg.WebSocketReadTimeout <= cfg.WebSocketPingInterval {
		t.Fatal("expected websocket read timeout to exceed ping interval")
	}
	if cfg.CollisionsEnabled {
		t.Fatal("expected collisions to default to disabled")
	}

	if cfg.KalmanFilterEnabled {
		t.Fatal("expected kalman filter to default to disabled")
	}
	if cfg.KalmanLocationMaxPoints != 8 {
		t.Fatalf("unexpected kalman max points: %d", cfg.KalmanLocationMaxPoints)
	}
	if cfg.KalmanLocationMaxAge != 10*time.Second {
		t.Fatalf("unexpected kalman max age: %s", cfg.KalmanLocationMaxAge)
	}
	if cfg.KalmanEmitMaxFrequencyHz != 0 {
		t.Fatalf("unexpected kalman max frequency: %v", cfg.KalmanEmitMaxFrequencyHz)
	}
}

func TestOIDCRequiresIssuer(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":   "oidc",
		"AUTH_ISSUER": "",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestEnabledAuthRequiresPermissionsFile(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":               "static",
		"AUTH_STATIC_PUBLIC_KEYS": "key",
		"AUTH_PERMISSIONS_FILE":   "",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestScopeBindingsConfigRequiresEnabledJWTWithIssuerAndAudience(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		key   string
		value string
	}{
		{name: "valid"},
		{name: "auth disabled", key: "AUTH_ENABLED", value: "false"},
		{name: "no JWT mode", key: "AUTH_MODE", value: "none"},
		{name: "missing issuer", key: "AUTH_ISSUER"},
		{name: "missing audience", key: "AUTH_AUDIENCE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			settings := map[string]string{
				"AUTH_MODE":                "static",
				"AUTH_STATIC_PUBLIC_KEYS":  "key",
				"AUTH_SCOPE_BINDINGS_FILE": "bindings.json",
				"AUTH_ISSUER":              "https://identity.example.com",
				"AUTH_AUDIENCE":            "hub",
			}
			if tt.key != "" {
				settings[tt.key] = tt.value
				if _, err := configFromMap(settings); err == nil {
					t.Fatal("expected validation error")
				}
				return
			}
			cfg, err := configFromMap(settings)
			if err != nil || cfg.Auth.ScopeBindingsFile != "bindings.json" {
				t.Fatalf("unexpected scope configuration: %q, %v", cfg.Auth.ScopeBindingsFile, err)
			}
		})
	}
}

func TestTransientStateSettingsMustBePositive(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":          "none",
		"STATE_LOCATION_TTL": "0s",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestRequestBodyLimitMustBePositive(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":                     "none",
		"HTTP_REQUEST_BODY_LIMIT_BYTES": "0",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestWebSocketReadTimeoutMustExceedPingInterval(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":               "none",
		"WEBSOCKET_READ_TIMEOUT":  "30s",
		"WEBSOCKET_PING_INTERVAL": "30s",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestDerivedLocationBufferMustBePositive(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":               "none",
		"DERIVED_LOCATION_BUFFER": "0",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestNativeLocationBufferMustBePositive(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":              "none",
		"NATIVE_LOCATION_BUFFER": "0",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestEventBusSubscriberBufferMustBePositive(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":                   "none",
		"EVENT_BUS_SUBSCRIBER_BUFFER": "0",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestPprofRatesMustBeNonNegative(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":                    "none",
		"PPROF_MUTEX_PROFILE_FRACTION": "-1",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}

	_, err = configFromMap(map[string]string{
		"AUTH_MODE":                "none",
		"PPROF_BLOCK_PROFILE_RATE": "-1",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestKalmanLocationMaxPointsMustExceedOne(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":                  "none",
		"KALMAN_LOCATION_MAX_POINTS": "1",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestKalmanLocationMaxAgeMustBePositive(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":               "none",
		"KALMAN_LOCATION_MAX_AGE": "0s",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestKalmanEmitMaxFrequencyMustBeNonNegative(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE":                    "none",
		"KALMAN_EMIT_MAX_FREQUENCY_HZ": "-1",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestValidHubIDLoadsSuccessfully(t *testing.T) {
	t.Parallel()

	cfg, err := configFromMap(map[string]string{
		"AUTH_MODE": "none",
		"HUB_ID":    "4f630dd4-e5f2-4398-9970-c63cad9bc109",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HubID != "4f630dd4-e5f2-4398-9970-c63cad9bc109" {
		t.Fatalf("unexpected hub id: %s", cfg.HubID)
	}
}

func TestInvalidHubIDFailsValidation(t *testing.T) {
	t.Parallel()

	_, err := configFromMap(map[string]string{
		"AUTH_MODE": "none",
		"HUB_ID":    "not-a-uuid",
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
}

func TestMQTTHandlerLimits(t *testing.T) {
	cfg, err := configFromMap(map[string]string{"AUTH_MODE": "none"})
	if err != nil || cfg.MQTTHandlerWorkers != 4 || cfg.MQTTHandlerBuffer != 1024 {
		t.Fatalf("unexpected MQTT defaults: workers=%d buffer=%d err=%v", cfg.MQTTHandlerWorkers, cfg.MQTTHandlerBuffer, err)
	}
	cfg, err = configFromMap(map[string]string{"AUTH_MODE": "none", "MQTT_HANDLER_WORKERS": "2", "MQTT_HANDLER_BUFFER": "16"})
	if err != nil || cfg.MQTTHandlerWorkers != 2 || cfg.MQTTHandlerBuffer != 16 {
		t.Fatal("MQTT handler overrides not applied")
	}
	for _, key := range []string{"MQTT_HANDLER_WORKERS", "MQTT_HANDLER_BUFFER"} {
		for _, value := range []string{"0", "-1"} {
			if _, err := configFromMap(map[string]string{"AUTH_MODE": "none", key: value}); err == nil {
				t.Fatalf("accepted %s=%s", key, value)
			}
		}
	}
}
