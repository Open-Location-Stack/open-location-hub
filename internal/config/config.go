package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/google/uuid"
)

type lookupEnvFunc func(string) (string, bool)

// Config contains the hub runtime configuration loaded from environment
// variables.
type Config struct {
	HTTPListenAddr                        string
	HTTPRequestBodyLimitBytes             int64
	LogLevel                              string
	Telemetry                             TelemetryConfig
	HubID                                 string
	HubLabel                              string
	ResetHubID                            bool
	PostgresURL                           string
	KafkaShadow                           KafkaShadowConfig
	ExplicitTrackableProviders            ingest.ExplicitTrackableProviders
	MQTTBrokerURL                         string
	MQTTHandlerWorkers                    int
	MQTTHandlerBuffer                     int
	MQTTPublishWorkers                    int
	MQTTTrustedLocationProviders          []string
	WebSocketWriteTimeout                 time.Duration
	WebSocketReadTimeout                  time.Duration
	WebSocketPingInterval                 time.Duration
	WebSocketOutboundBuffer               int
	EventBusSubscriberBuffer              int
	NativeLocationBuffer                  int
	DerivedLocationBuffer                 int
	PPROFEnabled                          bool
	PPROFMutexProfileFraction             int
	PPROFBlockProfileRate                 int
	StateLocationTTL                      time.Duration
	StateProximityTTL                     time.Duration
	StateDedupTTL                         time.Duration
	MetadataReconcileInterval             time.Duration
	RPCTimeout                            time.Duration
	RPCAnnouncementInterval               time.Duration
	RPCHandlerID                          string
	CollisionsEnabled                     bool
	CollisionStateTTL                     time.Duration
	KalmanFilterEnabled                   bool
	KalmanLocationMaxPoints               int
	KalmanLocationMaxAge                  time.Duration
	KalmanEmitMaxFrequencyHz              float64
	ProximityResolutionEntryConfidenceMin float64
	ProximityResolutionExitGraceDuration  time.Duration
	ProximityResolutionBoundaryGrace      float64
	ProximityResolutionMinDwellDuration   time.Duration
	ProximityResolutionPositionMode       string
	ProximityResolutionFallbackRadius     float64
	ProximityResolutionStaleStateTTL      time.Duration
	Auth                                  AuthConfig
}

// AuthConfig contains authentication and authorization configuration.
type AuthConfig struct {
	Mode                string
	Audience            []string
	Issuer              string
	AllowedAlgs         []string
	ClockSkew           time.Duration
	StaticPublicKeys    []string
	OIDCJWKSRefreshTTL  time.Duration
	HTTPTimeout         time.Duration
	PermissionsFile     string
	ScopeBindingsFile   string
	RolesClaim          string
	OwnedResourcesClaim string
	Enabled             bool
}

// TelemetryConfig contains OpenTelemetry export settings for the hub runtime.
type TelemetryConfig struct {
	Enabled               bool
	MetricsEnabled        bool
	TracesEnabled         bool
	LogsEnabled           bool
	OTLPEndpoint          string
	OTLPTracesEndpoint    string
	OTLPMetricsEndpoint   string
	OTLPLogsEndpoint      string
	OTLPHeaders           map[string]string
	Insecure              bool
	ExportTimeout         time.Duration
	MetricsExportInterval time.Duration
	MetricsExportTimeout  time.Duration
	TraceSampleRatio      float64
	ServiceName           string
	ServiceVersion        string
	DeploymentEnvironment string
	DebugIdentifiers      bool
}

// FromEnv loads Config from environment variables and validates the result.
func FromEnv() (Config, error) {
	return fromLookupEnv(os.LookupEnv)
}

func fromLookupEnv(lookup lookupEnvFunc) (Config, error) {
	cfg := Config{
		HTTPListenAddr:            envWithLookup(lookup, "HTTP_LISTEN_ADDR", ":8080"),
		HTTPRequestBodyLimitBytes: int64EnvWithLookup(lookup, "HTTP_REQUEST_BODY_LIMIT_BYTES", 4*1024*1024),
		LogLevel:                  envWithLookup(lookup, "LOG_LEVEL", "info"),
		Telemetry: TelemetryConfig{
			Enabled:               boolEnvWithLookup(lookup, "OTEL_ENABLED", false),
			MetricsEnabled:        boolEnvWithLookup(lookup, "OTEL_METRICS_ENABLED", true),
			TracesEnabled:         boolEnvWithLookup(lookup, "OTEL_TRACES_ENABLED", true),
			LogsEnabled:           boolEnvWithLookup(lookup, "OTEL_LOGS_ENABLED", true),
			OTLPEndpoint:          strings.TrimSpace(envWithLookup(lookup, "OTEL_EXPORTER_OTLP_ENDPOINT", "")),
			OTLPTracesEndpoint:    strings.TrimSpace(envWithLookup(lookup, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")),
			OTLPMetricsEndpoint:   strings.TrimSpace(envWithLookup(lookup, "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")),
			OTLPLogsEndpoint:      strings.TrimSpace(envWithLookup(lookup, "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")),
			OTLPHeaders:           headerMapEnvWithLookup(lookup, "OTEL_EXPORTER_OTLP_HEADERS", ""),
			Insecure:              boolEnvWithLookup(lookup, "OTEL_EXPORTER_OTLP_INSECURE", false),
			ExportTimeout:         durationEnvWithLookup(lookup, "OTEL_EXPORTER_OTLP_TIMEOUT", 10*time.Second),
			MetricsExportInterval: durationEnvWithLookup(lookup, "OTEL_METRIC_EXPORT_INTERVAL", 15*time.Second),
			MetricsExportTimeout:  durationEnvWithLookup(lookup, "OTEL_METRIC_EXPORT_TIMEOUT", 10*time.Second),
			TraceSampleRatio:      floatEnvWithLookup(lookup, "OTEL_TRACE_SAMPLE_RATIO", 1),
			ServiceName:           strings.TrimSpace(envWithLookup(lookup, "OTEL_SERVICE_NAME", "open-location-hub")),
			ServiceVersion:        strings.TrimSpace(envWithLookup(lookup, "OTEL_SERVICE_VERSION", "")),
			DeploymentEnvironment: strings.TrimSpace(envWithLookup(lookup, "OTEL_DEPLOYMENT_ENVIRONMENT", "")),
			DebugIdentifiers:      boolEnvWithLookup(lookup, "OTEL_DEBUG_IDENTIFIERS", false),
		},
		HubID:                                 strings.TrimSpace(envWithLookup(lookup, "HUB_ID", "")),
		HubLabel:                              strings.TrimSpace(envWithLookup(lookup, "HUB_LABEL", "")),
		ResetHubID:                            boolEnvWithLookup(lookup, "RESET_HUB_ID", false),
		PostgresURL:                           envWithLookup(lookup, "POSTGRES_URL", "postgres://postgres:postgres@localhost:5432/openrtls?sslmode=disable"),
		MQTTHandlerWorkers:                    intEnvWithLookup(lookup, "MQTT_HANDLER_WORKERS", 4),
		MQTTHandlerBuffer:                     intEnvWithLookup(lookup, "MQTT_HANDLER_BUFFER", 1024),
		MQTTPublishWorkers:                    intEnvWithLookup(lookup, "MQTT_PUBLISH_WORKERS", 16),
		MQTTTrustedLocationProviders:          csvEnvWithLookup(lookup, "MQTT_TRUSTED_LOCATION_PROVIDERS", ""),
		MQTTBrokerURL:                         envWithLookup(lookup, "MQTT_BROKER_URL", "tcp://localhost:1883"),
		WebSocketWriteTimeout:                 durationEnvWithLookup(lookup, "WEBSOCKET_WRITE_TIMEOUT", 5*time.Second),
		WebSocketReadTimeout:                  durationEnvWithLookup(lookup, "WEBSOCKET_READ_TIMEOUT", time.Minute),
		WebSocketPingInterval:                 durationEnvWithLookup(lookup, "WEBSOCKET_PING_INTERVAL", 30*time.Second),
		WebSocketOutboundBuffer:               intEnvWithLookup(lookup, "WEBSOCKET_OUTBOUND_BUFFER", 256),
		EventBusSubscriberBuffer:              intEnvWithLookup(lookup, "EVENT_BUS_SUBSCRIBER_BUFFER", 1024),
		NativeLocationBuffer:                  intEnvWithLookup(lookup, "NATIVE_LOCATION_BUFFER", 2048),
		DerivedLocationBuffer:                 intEnvWithLookup(lookup, "DERIVED_LOCATION_BUFFER", 1024),
		PPROFEnabled:                          boolEnvWithLookup(lookup, "PPROF_ENABLED", false),
		PPROFMutexProfileFraction:             intEnvWithLookup(lookup, "PPROF_MUTEX_PROFILE_FRACTION", 0),
		PPROFBlockProfileRate:                 intEnvWithLookup(lookup, "PPROF_BLOCK_PROFILE_RATE", 0),
		StateLocationTTL:                      durationEnvWithLookup(lookup, "STATE_LOCATION_TTL", 10*time.Minute),
		StateProximityTTL:                     durationEnvWithLookup(lookup, "STATE_PROXIMITY_TTL", 5*time.Minute),
		StateDedupTTL:                         durationEnvWithLookup(lookup, "STATE_DEDUP_TTL", 2*time.Minute),
		MetadataReconcileInterval:             durationEnvWithLookup(lookup, "METADATA_RECONCILE_INTERVAL", 30*time.Second),
		RPCTimeout:                            durationEnvWithLookup(lookup, "RPC_TIMEOUT", 5*time.Second),
		RPCAnnouncementInterval:               durationEnvWithLookup(lookup, "RPC_ANNOUNCEMENT_INTERVAL", time.Minute),
		RPCHandlerID:                          envWithLookup(lookup, "RPC_HANDLER_ID", "open-location-hub"),
		CollisionsEnabled:                     boolEnvWithLookup(lookup, "COLLISIONS_ENABLED", false),
		CollisionStateTTL:                     durationEnvWithLookup(lookup, "COLLISION_STATE_TTL", 2*time.Minute),
		KalmanFilterEnabled:                   boolEnvWithLookup(lookup, "KALMAN_FILTER_ENABLED", false),
		KalmanLocationMaxPoints:               intEnvWithLookup(lookup, "KALMAN_LOCATION_MAX_POINTS", 8),
		KalmanLocationMaxAge:                  durationEnvWithLookup(lookup, "KALMAN_LOCATION_MAX_AGE", 10*time.Second),
		KalmanEmitMaxFrequencyHz:              floatEnvWithLookup(lookup, "KALMAN_EMIT_MAX_FREQUENCY_HZ", 0),
		ProximityResolutionEntryConfidenceMin: floatEnvWithLookup(lookup, "PROXIMITY_RESOLUTION_ENTRY_CONFIDENCE_MIN", 0),
		ProximityResolutionExitGraceDuration:  durationEnvWithLookup(lookup, "PROXIMITY_RESOLUTION_EXIT_GRACE_DURATION", 0),
		ProximityResolutionBoundaryGrace:      floatEnvWithLookup(lookup, "PROXIMITY_RESOLUTION_BOUNDARY_GRACE_DISTANCE", 0),
		ProximityResolutionMinDwellDuration:   durationEnvWithLookup(lookup, "PROXIMITY_RESOLUTION_MIN_DWELL_DURATION", 0),
		ProximityResolutionPositionMode:       envWithLookup(lookup, "PROXIMITY_RESOLUTION_POSITION_MODE", "zone_position"),
		ProximityResolutionFallbackRadius:     floatEnvWithLookup(lookup, "PROXIMITY_RESOLUTION_FALLBACK_RADIUS", 0),
		ProximityResolutionStaleStateTTL:      durationEnvWithLookup(lookup, "PROXIMITY_RESOLUTION_STALE_STATE_TTL", 10*time.Minute),
		Auth: AuthConfig{
			Mode:                envWithLookup(lookup, "AUTH_MODE", "none"),
			Audience:            csvEnvWithLookup(lookup, "AUTH_AUDIENCE", "open-location-hub"),
			Issuer:              envWithLookup(lookup, "AUTH_ISSUER", ""),
			AllowedAlgs:         csvEnvWithLookup(lookup, "AUTH_ALLOWED_ALGS", "RS256"),
			ClockSkew:           durationEnvWithLookup(lookup, "AUTH_CLOCK_SKEW", 30*time.Second),
			StaticPublicKeys:    csvEnvWithLookup(lookup, "AUTH_STATIC_PUBLIC_KEYS", ""),
			OIDCJWKSRefreshTTL:  durationEnvWithLookup(lookup, "AUTH_OIDC_REFRESH_TTL", 10*time.Minute),
			HTTPTimeout:         durationEnvWithLookup(lookup, "AUTH_HTTP_TIMEOUT", 5*time.Second),
			PermissionsFile:     envWithLookup(lookup, "AUTH_PERMISSIONS_FILE", "config/auth/permissions.yaml"),
			ScopeBindingsFile:   envWithLookup(lookup, "AUTH_SCOPE_BINDINGS_FILE", ""),
			RolesClaim:          envWithLookup(lookup, "AUTH_ROLES_CLAIM", "groups"),
			OwnedResourcesClaim: envWithLookup(lookup, "AUTH_OWNED_RESOURCES_CLAIM", "owned_resources"),
			Enabled:             boolEnvWithLookup(lookup, "AUTH_ENABLED", true),
		},
	}

	if err := cfg.Auth.Validate(); err != nil {
		return Config{}, err
	}
	if ids := cfg.MQTTTrustedLocationProviders; len(ids) != 0 {
		if cfg.Auth.ScopeBindingsFile == "" {
			return Config{}, fmt.Errorf("MQTT_TRUSTED_LOCATION_PROVIDERS requires AUTH_SCOPE_BINDINGS_FILE")
		}
		seen := make(map[string]struct{}, len(ids))
		for i, id := range ids {
			if id == "" || !utf8.ValidString(id) || strings.ContainsAny(id, "/+#") || strings.IndexFunc(id, unicode.IsControl) >= 0 {
				return Config{}, fmt.Errorf("MQTT_TRUSTED_LOCATION_PROVIDERS entry %d must be one nonempty literal MQTT topic level", i+1)
			}
			if _, ok := seen[id]; ok {
				return Config{}, fmt.Errorf("MQTT_TRUSTED_LOCATION_PROVIDERS entry %d repeats a provider", i+1)
			}
			seen[id] = struct{}{}
		}
	}
	if cfg.StateLocationTTL <= 0 {
		return Config{}, fmt.Errorf("STATE_LOCATION_TTL must be > 0")
	}
	if cfg.WebSocketWriteTimeout <= 0 {
		return Config{}, fmt.Errorf("WEBSOCKET_WRITE_TIMEOUT must be > 0")
	}
	if cfg.WebSocketReadTimeout <= 0 {
		return Config{}, fmt.Errorf("WEBSOCKET_READ_TIMEOUT must be > 0")
	}
	if cfg.WebSocketPingInterval <= 0 {
		return Config{}, fmt.Errorf("WEBSOCKET_PING_INTERVAL must be > 0")
	}
	if cfg.WebSocketReadTimeout <= cfg.WebSocketPingInterval {
		return Config{}, fmt.Errorf("WEBSOCKET_READ_TIMEOUT must be greater than WEBSOCKET_PING_INTERVAL")
	}
	if cfg.HTTPRequestBodyLimitBytes <= 0 {
		return Config{}, fmt.Errorf("HTTP_REQUEST_BODY_LIMIT_BYTES must be > 0")
	}
	if cfg.HubID != "" {
		if _, err := uuid.Parse(cfg.HubID); err != nil {
			return Config{}, fmt.Errorf("HUB_ID must be a valid UUID: %w", err)
		}
	}
	if cfg.MQTTHandlerWorkers <= 0 {
		return Config{}, fmt.Errorf("MQTT_HANDLER_WORKERS must be > 0")
	}
	if cfg.MQTTHandlerBuffer <= 0 {
		return Config{}, fmt.Errorf("MQTT_HANDLER_BUFFER must be > 0")
	}
	if cfg.MQTTPublishWorkers <= 0 {
		return Config{}, fmt.Errorf("MQTT_PUBLISH_WORKERS must be > 0")
	}
	if cfg.WebSocketOutboundBuffer <= 0 {
		return Config{}, fmt.Errorf("WEBSOCKET_OUTBOUND_BUFFER must be > 0")
	}
	if cfg.EventBusSubscriberBuffer <= 0 {
		return Config{}, fmt.Errorf("EVENT_BUS_SUBSCRIBER_BUFFER must be > 0")
	}
	if cfg.NativeLocationBuffer <= 0 {
		return Config{}, fmt.Errorf("NATIVE_LOCATION_BUFFER must be > 0")
	}
	if cfg.DerivedLocationBuffer <= 0 {
		return Config{}, fmt.Errorf("DERIVED_LOCATION_BUFFER must be > 0")
	}
	if cfg.PPROFMutexProfileFraction < 0 {
		return Config{}, fmt.Errorf("PPROF_MUTEX_PROFILE_FRACTION must be >= 0")
	}
	if cfg.PPROFBlockProfileRate < 0 {
		return Config{}, fmt.Errorf("PPROF_BLOCK_PROFILE_RATE must be >= 0")
	}
	if cfg.StateProximityTTL <= 0 {
		return Config{}, fmt.Errorf("STATE_PROXIMITY_TTL must be > 0")
	}
	if cfg.StateDedupTTL <= 0 {
		return Config{}, fmt.Errorf("STATE_DEDUP_TTL must be > 0")
	}
	if cfg.MetadataReconcileInterval <= 0 {
		return Config{}, fmt.Errorf("METADATA_RECONCILE_INTERVAL must be > 0")
	}
	if cfg.RPCTimeout <= 0 {
		return Config{}, fmt.Errorf("RPC_TIMEOUT must be > 0")
	}
	if cfg.RPCAnnouncementInterval <= 0 {
		return Config{}, fmt.Errorf("RPC_ANNOUNCEMENT_INTERVAL must be > 0")
	}
	if strings.TrimSpace(cfg.RPCHandlerID) == "" {
		return Config{}, fmt.Errorf("RPC_HANDLER_ID must not be empty")
	}
	if cfg.CollisionStateTTL <= 0 {
		return Config{}, fmt.Errorf("COLLISION_STATE_TTL must be > 0")
	}

	if cfg.KalmanLocationMaxPoints <= 1 {
		return Config{}, fmt.Errorf("KALMAN_LOCATION_MAX_POINTS must be > 1")
	}
	if cfg.KalmanLocationMaxAge <= 0 {
		return Config{}, fmt.Errorf("KALMAN_LOCATION_MAX_AGE must be > 0")
	}
	if cfg.KalmanEmitMaxFrequencyHz < 0 {
		return Config{}, fmt.Errorf("KALMAN_EMIT_MAX_FREQUENCY_HZ must be >= 0")
	}
	if cfg.ProximityResolutionEntryConfidenceMin < 0 {
		return Config{}, fmt.Errorf("PROXIMITY_RESOLUTION_ENTRY_CONFIDENCE_MIN must be >= 0")
	}
	if cfg.ProximityResolutionExitGraceDuration < 0 {
		return Config{}, fmt.Errorf("PROXIMITY_RESOLUTION_EXIT_GRACE_DURATION must be >= 0")
	}
	if cfg.ProximityResolutionBoundaryGrace < 0 {
		return Config{}, fmt.Errorf("PROXIMITY_RESOLUTION_BOUNDARY_GRACE_DISTANCE must be >= 0")
	}
	if cfg.ProximityResolutionMinDwellDuration < 0 {
		return Config{}, fmt.Errorf("PROXIMITY_RESOLUTION_MIN_DWELL_DURATION must be >= 0")
	}
	if cfg.ProximityResolutionPositionMode != "zone_position" {
		return Config{}, fmt.Errorf("PROXIMITY_RESOLUTION_POSITION_MODE must be zone_position")
	}
	if cfg.ProximityResolutionFallbackRadius < 0 {
		return Config{}, fmt.Errorf("PROXIMITY_RESOLUTION_FALLBACK_RADIUS must be >= 0")
	}
	if cfg.ProximityResolutionStaleStateTTL <= 0 {
		return Config{}, fmt.Errorf("PROXIMITY_RESOLUTION_STALE_STATE_TTL must be > 0")
	}
	if err := cfg.Telemetry.Validate(); err != nil {
		return Config{}, err
	}
	kafkaShadow, err := loadKafkaShadow(lookup)
	if err != nil {
		return Config{}, err
	}
	cfg.KafkaShadow = kafkaShadow
	if ids := csvEnvWithLookup(lookup, "HUB_EXPLICIT_TRACKABLE_PROVIDERS", ""); len(ids) != 0 {
		cfg.ExplicitTrackableProviders = make(ingest.ExplicitTrackableProviders, len(ids))
		for _, id := range ids {
			if id == "" {
				return Config{}, fmt.Errorf("HUB_EXPLICIT_TRACKABLE_PROVIDERS cannot contain an empty provider ID")
			}
			cfg.ExplicitTrackableProviders[id] = struct{}{}
		}
	}
	return cfg, nil
}

// Validate checks that the authentication settings are internally consistent.
func (a AuthConfig) Validate() error {
	if a.ScopeBindingsFile != "" {
		if !a.Enabled || a.Mode == "none" {
			return fmt.Errorf("AUTH_SCOPE_BINDINGS_FILE requires enabled JWT authentication")
		}
		if strings.TrimSpace(a.Issuer) == "" {
			return fmt.Errorf("AUTH_SCOPE_BINDINGS_FILE requires AUTH_ISSUER")
		}
		if len(clean(a.Audience)) == 0 {
			return fmt.Errorf("AUTH_SCOPE_BINDINGS_FILE requires AUTH_AUDIENCE")
		}
	}
	if !a.Enabled {
		return nil
	}
	switch a.Mode {
	case "none":
		return nil
	case "oidc":
		if a.Issuer == "" {
			return fmt.Errorf("AUTH_ISSUER is required for AUTH_MODE=oidc")
		}
	case "static":
		if len(clean(a.StaticPublicKeys)) == 0 {
			return fmt.Errorf("AUTH_STATIC_PUBLIC_KEYS is required for AUTH_MODE=static")
		}
	case "hybrid":
		if a.Issuer == "" && len(clean(a.StaticPublicKeys)) == 0 {
			return fmt.Errorf("AUTH_MODE=hybrid requires AUTH_ISSUER and/or AUTH_STATIC_PUBLIC_KEYS")
		}
	default:
		return fmt.Errorf("unsupported AUTH_MODE=%q", a.Mode)
	}
	if a.PermissionsFile == "" {
		return fmt.Errorf("AUTH_PERMISSIONS_FILE is required when auth is enabled")
	}
	if a.RolesClaim == "" {
		return fmt.Errorf("AUTH_ROLES_CLAIM is required when auth is enabled")
	}
	if a.OwnedResourcesClaim == "" {
		return fmt.Errorf("AUTH_OWNED_RESOURCES_CLAIM is required when auth is enabled")
	}
	return nil
}

func clean(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Validate checks telemetry settings for internal consistency.
func (t TelemetryConfig) Validate() error {
	if !t.Enabled {
		return nil
	}
	if !t.MetricsEnabled && !t.TracesEnabled && !t.LogsEnabled {
		return fmt.Errorf("OTEL_ENABLED requires at least one of metrics, traces, or logs to be enabled")
	}
	if strings.TrimSpace(t.OTLPEndpoint) == "" &&
		strings.TrimSpace(t.OTLPTracesEndpoint) == "" &&
		strings.TrimSpace(t.OTLPMetricsEndpoint) == "" &&
		strings.TrimSpace(t.OTLPLogsEndpoint) == "" {
		return fmt.Errorf("OTEL_ENABLED requires OTEL_EXPORTER_OTLP_ENDPOINT or a signal-specific OTLP endpoint")
	}
	if t.ExportTimeout <= 0 {
		return fmt.Errorf("OTEL_EXPORTER_OTLP_TIMEOUT must be > 0")
	}
	if t.MetricsExportInterval <= 0 {
		return fmt.Errorf("OTEL_METRIC_EXPORT_INTERVAL must be > 0")
	}
	if t.MetricsExportTimeout <= 0 {
		return fmt.Errorf("OTEL_METRIC_EXPORT_TIMEOUT must be > 0")
	}
	if t.TraceSampleRatio < 0 || t.TraceSampleRatio > 1 {
		return fmt.Errorf("OTEL_TRACE_SAMPLE_RATIO must be between 0 and 1")
	}
	if strings.TrimSpace(t.ServiceName) == "" {
		return fmt.Errorf("OTEL_SERVICE_NAME must not be empty when telemetry is enabled")
	}
	return nil
}

func envWithLookup(lookup lookupEnvFunc, k, d string) string {
	if v, ok := lookup(k); ok {
		return v
	}
	return d
}

func headerMapEnvWithLookup(lookup lookupEnvFunc, k, d string) map[string]string {
	values := strings.TrimSpace(envWithLookup(lookup, k, d))
	if values == "" {
		return nil
	}
	out := map[string]string{}
	for _, item := range strings.Split(values, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.SplitN(item, "=", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if key == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func csvEnvWithLookup(lookup lookupEnvFunc, k, d string) []string {
	v := envWithLookup(lookup, k, d)
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func durationEnvWithLookup(lookup lookupEnvFunc, k string, d time.Duration) time.Duration {
	v := envWithLookup(lookup, k, "")
	if v == "" {
		return d
	}
	x, err := time.ParseDuration(v)
	if err != nil {
		return d
	}
	return x
}

func boolEnvWithLookup(lookup lookupEnvFunc, k string, d bool) bool {
	v := envWithLookup(lookup, k, "")
	if v == "" {
		return d
	}
	x, err := strconv.ParseBool(v)
	if err != nil {
		return d
	}
	return x
}

func floatEnvWithLookup(lookup lookupEnvFunc, k string, d float64) float64 {
	v := envWithLookup(lookup, k, "")
	if v == "" {
		return d
	}
	x, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return d
	}
	return x
}

func intEnvWithLookup(lookup lookupEnvFunc, k string, d int) int {
	v := envWithLookup(lookup, k, "")
	if v == "" {
		return d
	}
	x, err := strconv.Atoi(v)
	if err != nil {
		return d
	}
	return x
}

func int64EnvWithLookup(lookup lookupEnvFunc, k string, d int64) int64 {
	v := envWithLookup(lookup, k, "")
	if v == "" {
		return d
	}
	x, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return d
	}
	return x
}
