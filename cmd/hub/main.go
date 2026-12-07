package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/httpapi/handlers"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/hubmeta"
	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/formation-res/open-location-hub/internal/mqtt"
	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/formation-res/open-location-hub/internal/rpc"
	"github.com/formation-res/open-location-hub/internal/storage/postgres"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/formation-res/open-location-hub/internal/stream"
	"github.com/formation-res/open-location-hub/internal/ws"
	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
)

const shutdownTimeout = 10 * time.Second

type mqttRuntimeClient interface {
	rpc.Publisher
	rpc.ConnectAwarePublisher
	Close() error
}

type rpcRuntimeBridge interface {
	handlers.RPCBridge
	Close() error
}

type httpServer interface {
	ListenAndServe() error
	Shutdown(ctx context.Context) error
}

type runtimeCloser interface {
	Close() error
}

type runtimeDeps struct {
	loadConfig           func() (config.Config, error)
	newLogger            func(string) (*zap.Logger, func(), error)
	openQueries          func(context.Context, string) (sqlcgen.Querier, runtimeCloser, error)
	newMQTT              func(*zap.Logger, string, mqtt.HandlerConfig) (mqttRuntimeClient, error)
	newAuthenticator     func(context.Context, config.AuthConfig) (auth.Authenticator, error)
	loadRegistry         func(string) (*auth.Registry, error)
	resolveHubMetadata   func(context.Context, sqlcgen.Querier, config.Config) (hubmeta.Metadata, error)
	newEventBus          func() *hub.EventBus
	newService           func(*zap.Logger, sqlcgen.Querier, *hub.EventBus, hub.Config) (*hub.Service, error)
	eventPublisherHandle func(mqttRuntimeClient) func(context.Context, hub.Event) error
	newRPCBridge         func(*zap.Logger, rpc.Publisher, rpc.Config) (rpcRuntimeBridge, error)
	newHTTPServer        func(string, http.Handler) httpServer
}

var defaultRuntime = runtimeDeps{
	loadConfig: config.FromEnv,
	newLogger:  observability.NewLogger,
	openQueries: func(ctx context.Context, dsn string) (sqlcgen.Querier, runtimeCloser, error) {
		pool, err := postgres.NewPool(ctx, dsn)
		if err != nil {
			return nil, nil, err
		}
		return sqlcgen.New(pool), runtimeCloserFunc(func() error {
			pool.Close()
			return nil
		}), nil
	},
	newMQTT:            authlessNewMQTT,
	newAuthenticator:   auth.NewAuthenticator,
	loadRegistry:       auth.LoadRegistry,
	resolveHubMetadata: hubmeta.Resolve,
	newEventBus:        hub.NewEventBus,
	newService:         hub.New,
	eventPublisherHandle: func(client mqttRuntimeClient) func(context.Context, hub.Event) error {
		if concrete, ok := client.(*mqtt.Client); ok {
			return mqtt.NewEventPublisher(concrete).Handle
		}
		return func(context.Context, hub.Event) error { return nil }
	},
	newRPCBridge: func(logger *zap.Logger, publisher rpc.Publisher, cfg rpc.Config) (rpcRuntimeBridge, error) {
		return rpc.NewBridge(logger, publisher, cfg)
	},
	newHTTPServer: func(addr string, handler http.Handler) httpServer {
		return &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 5 * time.Second,
		}
	},
}

func authlessNewMQTT(logger *zap.Logger, brokerURL string, handlers mqtt.HandlerConfig) (mqttRuntimeClient, error) {
	return mqtt.NewClient(logger, brokerURL, handlers)
}

type runtimeCloserFunc func() error

func (fn runtimeCloserFunc) Close() error { return fn() }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := runCommand(ctx, os.Args[1:]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "open-location-hub: %v\n", err)
		os.Exit(1)
	}
}

func runCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return run(ctx)
	}
	if len(args) == 1 {
		switch args[0] {
		case "ingress-location-processor":
			return runIngressLocationProcessor(ctx)
		case "location-kalman-filter-processor":
			return runLocationKalmanFilterProcessor(ctx)
		case "geofence-processor":
			return runGeofenceProcessor(ctx)
		case "collision-processor":
			return runCollisionProcessor(ctx)
		case "config-relay":
			return runConfigRelay(ctx)
		case "db-prepare":
			return runDatabasePrepare(ctx)
		case "db-check":
			return runDatabaseCheck(ctx)
		}
	}
	return fmt.Errorf("expected no arguments, ingress-location-processor, location-kalman-filter-processor, geofence-processor, collision-processor, config-relay, db-prepare or db-check")
}

func run(ctx context.Context) error {
	return runWithRuntime(ctx, defaultRuntime)
}

func runWithRuntime(ctx context.Context, rt runtimeDeps) error {
	cfg, err := rt.loadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	configureProfiling(cfg)

	postgresStarted := time.Now()
	queries, closeQueries, err := rt.openQueries(ctx, cfg.PostgresURL)
	if err != nil {
		return fmt.Errorf("postgres init failed: %w", err)
	}
	defer func() { _ = closeQueries.Close() }()
	hubMeta, err := rt.resolveHubMetadata(ctx, queries, cfg)
	if err != nil {
		return fmt.Errorf("hub metadata init failed: %w", err)
	}

	telemetry, err := observability.NewRuntime(ctx, cfg.Telemetry, hubMeta.HubID)
	if err != nil {
		return fmt.Errorf("init telemetry: %w", err)
	}
	observability.SetGlobal(telemetry)
	defer observability.SetGlobal(nil)
	defer func() { _ = telemetry.Shutdown(context.WithoutCancel(ctx)) }()
	ctx = observability.WithRuntime(ctx, telemetry)
	telemetry.RecordDependencyEvent(ctx, "postgres", "init", "success")
	telemetry.RecordProcessingDuration(ctx, "postgres_init", "postgres", time.Since(postgresStarted))

	logger, cleanupLogger, err := rt.newLogger(cfg.LogLevel)
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	defer cleanupLogger()

	var appendObservations func(context.Context, []ingest.Observation) error
	var delivery *stream.Delivery
	if cfg.KafkaShadow.Enabled() {
		writer, err := stream.OpenIngress(ctx, cfg.KafkaShadow, hubMeta.HubID)
		if err != nil {
			return fmt.Errorf("initialize Kafka ingress: %w", err)
		}
		defer writer.Close()
		appendObservations = writer.Append
		delivery, err = stream.OpenDelivery(ctx, cfg.KafkaShadow, hubMeta.HubID, stream.DeliveryTopics{
			Estimates: workerEnv("KAFKA_ESTIMATE_TOPIC", "location-hub.motion-estimates.v1"),
			Fences:    os.Getenv("KAFKA_GATEWAY_FENCE_TOPIC"), Collisions: os.Getenv("KAFKA_GATEWAY_COLLISION_TOPIC"),
			StateTTL: max(cfg.StateLocationTTL, cfg.StateProximityTTL),
		})
		if err != nil {
			return fmt.Errorf("initialize Kafka delivery: %w", err)
		}
		defer delivery.Close()
	}

	mqttCtx, mqttSpan := telemetry.StartSpan(ctx, "runtime.mqtt.init")
	mq, err := rt.newMQTT(logger, cfg.MQTTBrokerURL, mqtt.HandlerConfig{Workers: cfg.MQTTHandlerWorkers, Buffer: cfg.MQTTHandlerBuffer})
	if err != nil {
		mqttSpan.RecordError(err)
		telemetry.RecordDependencyEvent(mqttCtx, "mqtt", "init", "failure")
		mqttSpan.End()
		return fmt.Errorf("mqtt init failed: %w", err)
	}
	telemetry.RecordDependencyEvent(mqttCtx, "mqtt", "init", "success")
	mqttSpan.End()
	defer func() { _ = mq.Close() }()

	authCtx, authSpan := telemetry.StartSpan(ctx, "runtime.auth.init")
	authenticator, err := rt.newAuthenticator(ctx, cfg.Auth)
	if err != nil {
		authSpan.RecordError(err)
		telemetry.RecordDependencyEvent(authCtx, "auth", "init", "failure")
		authSpan.End()
		return fmt.Errorf("auth init failed: %w", err)
	}
	telemetry.RecordDependencyEvent(authCtx, "auth", "init", "success")
	authSpan.End()
	var registry *auth.Registry
	if cfg.Auth.Enabled && cfg.Auth.Mode != "none" {
		registry, err = rt.loadRegistry(cfg.Auth.PermissionsFile)
		if err != nil {
			return fmt.Errorf("auth permissions init failed: %w", err)
		}
	}

	eventBus := rt.newEventBus()
	service, err := rt.newService(logger, queries, eventBus, hub.Config{
		HubID:                                 hubMeta.HubID,
		AppendObservations:                    appendObservations,
		LocationTTL:                           cfg.StateLocationTTL,
		ProximityTTL:                          cfg.StateProximityTTL,
		DedupTTL:                              cfg.StateDedupTTL,
		NativeLocationBuffer:                  cfg.NativeLocationBuffer,
		DerivedLocationBuffer:                 cfg.DerivedLocationBuffer,
		MetadataReconcileInterval:             cfg.MetadataReconcileInterval,
		CollisionsEnabled:                     cfg.CollisionsEnabled,
		CollisionStateTTL:                     cfg.CollisionStateTTL,
		KalmanFilterEnabled:                   cfg.KalmanFilterEnabled,
		KalmanLocationMaxPoints:               cfg.KalmanLocationMaxPoints,
		KalmanLocationMaxAge:                  cfg.KalmanLocationMaxAge,
		KalmanEmitMaxFrequencyHz:              cfg.KalmanEmitMaxFrequencyHz,
		ProximityResolutionEntryConfidenceMin: cfg.ProximityResolutionEntryConfidenceMin,
		ProximityResolutionExitGraceDuration:  cfg.ProximityResolutionExitGraceDuration,
		ProximityResolutionBoundaryGrace:      cfg.ProximityResolutionBoundaryGrace,
		ProximityResolutionMinDwellDuration:   cfg.ProximityResolutionMinDwellDuration,
		ProximityResolutionPositionMode:       cfg.ProximityResolutionPositionMode,
		ProximityResolutionFallbackRadius:     cfg.ProximityResolutionFallbackRadius,
		ProximityResolutionStaleStateTTL:      cfg.ProximityResolutionStaleStateTTL,
	})
	if err != nil {
		return fmt.Errorf("service init failed: %w", err)
	}
	service.Start(ctx)
	var cleanupMQTTPublisher func()
	if eventBus != nil {
		workers := max(1, cfg.MQTTPublishWorkers)
		channels, unsubscribeMQTTPublisher := eventBus.SubscribeSharded(hub.EventSubscriberMQTT, cfg.EventBusSubscriberBuffer, workers, mqttPublishShard(workers))
		mqttPublisherDone := runEventPublisher(ctx, logger, channels, rt.eventPublisherHandle(mq))
		cleanupMQTTPublisher = func() {
			unsubscribeMQTTPublisher()
			<-mqttPublisherDone
		}
	}
	if cleanupMQTTPublisher != nil {
		defer cleanupMQTTPublisher()
	}
	rpcCtx, rpcSpan := telemetry.StartSpan(ctx, "runtime.rpc.init")
	rpcBridge, err := rt.newRPCBridge(logger, mq, rpc.Config{
		Timeout:              cfg.RPCTimeout,
		HandlerID:            cfg.RPCHandlerID,
		AnnouncementInterval: cfg.RPCAnnouncementInterval,
		Authorizer:           registry,
		Identify: rpc.IdentifyConfig{
			ServiceName: hubMeta.Label,
			AuthMode:    cfg.Auth.Mode,
			HubID:       hubMeta.HubID,
		},
	})
	if err != nil {
		rpcSpan.RecordError(err)
		telemetry.RecordDependencyEvent(rpcCtx, "rpc", "init", "failure")
		rpcSpan.End()
		return fmt.Errorf("rpc bridge init failed: %w", err)
	}
	telemetry.RecordDependencyEvent(rpcCtx, "rpc", "init", "success")
	rpcSpan.End()
	defer func() { _ = rpcBridge.Close() }()

	if err := mq.Subscribe(mqtt.TopicLocationPubWildcard(), func(ctx context.Context, _ string, payload []byte) error {
		ctx = observability.WithIngestTransport(ctx, "mqtt")
		switch firstNonWhitespaceByte(payload) {
		case '[':
			var body []gen.Location
			if err := json.Unmarshal(payload, &body); err != nil {
				return err
			}
			return service.ProcessLocations(ctx, body)
		default:
			var single gen.Location
			if err := json.Unmarshal(payload, &single); err != nil {
				return err
			}
			return service.ProcessLocations(ctx, []gen.Location{single})
		}
	}); err != nil {
		return fmt.Errorf("mqtt location subscription failed: %w", err)
	}

	if err := mq.Subscribe(mqtt.TopicProximityWildcard(), func(ctx context.Context, _ string, payload []byte) error {
		ctx = observability.WithIngestTransport(ctx, "mqtt")
		switch firstNonWhitespaceByte(payload) {
		case '[':
			var body []gen.Proximity
			if err := json.Unmarshal(payload, &body); err != nil {
				return err
			}
			return service.ProcessProximities(ctx, body)
		default:
			var single gen.Proximity
			if err := json.Unmarshal(payload, &single); err != nil {
				return err
			}
			return service.ProcessProximities(ctx, []gen.Proximity{single})
		}
	}); err != nil {
		return fmt.Errorf("mqtt proximity subscription failed: %w", err)
	}

	r := chi.NewRouter()
	r.NotFound(handlers.WriteNotFound)
	r.MethodNotAllowed(handlers.WriteMethodNotAllowed)
	r.Use(observability.RequestLogger(logger))
	r.Use(auth.Middleware(authenticator, cfg.Auth, registry, r))

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	r.Get("/debug/runtime/drops", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(service.RuntimeStatsSnapshot()); err != nil {
			http.Error(w, "encode runtime drop diagnostics", http.StatusInternalServerError)
		}
	})
	if cfg.PPROFEnabled {
		registerPprofRoutes(r)
	}

	h := handlers.New(handlers.Dependencies{
		Logger:                logger,
		Service:               service,
		RPC:                   rpcBridge,
		RequestBodyLimitBytes: cfg.HTTPRequestBodyLimitBytes,
	})
	gen.HandlerWithOptions(h, gen.ChiServerOptions{
		BaseRouter:       r,
		ErrorHandlerFunc: handlers.WriteRequestError,
	})
	wsHub := ws.New(
		logger,
		service,
		eventBus,
		authenticator,
		registry,
		cfg.Auth,
		cfg.WebSocketWriteTimeout,
		cfg.WebSocketReadTimeout,
		cfg.WebSocketPingInterval,
		cfg.WebSocketOutboundBuffer,
		cfg.EventBusSubscriberBuffer,
		(delivery == nil && cfg.CollisionsEnabled) || os.Getenv("KAFKA_GATEWAY_COLLISION_TOPIC") != "",
	)
	r.Get("/v2/ws/socket", wsHub.Handle)

	srv := rt.newHTTPServer(cfg.HTTPListenAddr, r)

	serverErrCh := make(chan error, 1)
	deliveryErrCh := make(chan error, 1)
	if delivery != nil {
		go func() { deliveryErrCh <- delivery.Run(ctx, service) }()
	}
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		logger.Info("http server starting", observability.String("addr", cfg.HTTPListenAddr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrCh <- err
		}
	}()

	var deliveryErr error
	select {
	case err := <-serverErrCh:
		return fmt.Errorf("http server failed: %w", err)
	case deliveryErr = <-deliveryErrCh:
	case <-ctx.Done():
		logger.Info("shutdown requested", observability.Error(ctx.Err()))
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown failed: %w", err)
	}
	if deliveryErr != nil {
		return fmt.Errorf("stream delivery stopped: %w", deliveryErr)
	}
	<-serverDone

	return nil
}

func configureProfiling(cfg config.Config) {
	runtime.SetMutexProfileFraction(cfg.PPROFMutexProfileFraction)
	runtime.SetBlockProfileRate(cfg.PPROFBlockProfileRate)
}

func registerPprofRoutes(r chi.Router) {
	r.Get("/debug/pprof/", pprof.Index)
	r.Get("/debug/pprof/cmdline", pprof.Cmdline)
	r.Get("/debug/pprof/profile", pprof.Profile)
	r.Post("/debug/pprof/symbol", pprof.Symbol)
	r.Get("/debug/pprof/symbol", pprof.Symbol)
	r.Get("/debug/pprof/trace", pprof.Trace)
	for _, profile := range []string{"allocs", "block", "goroutine", "heap", "mutex", "threadcreate"} {
		r.Get("/debug/pprof/"+profile, pprof.Handler(profile).ServeHTTP)
	}
}

func runEventPublisher(ctx context.Context, logger *zap.Logger, channels []<-chan hub.Event, publish func(context.Context, hub.Event) error) <-chan struct{} {
	var running sync.WaitGroup
	for _, events := range channels {
		running.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case event, ok := <-events:
					if !ok || ctx.Err() != nil {
						return
					}
					if err := publish(ctx, event); err != nil && !errors.Is(err, context.Canceled) {
						logger.Warn("mqtt event publish failed", observability.Error(err))
					}
				}
			}
		})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		running.Wait()
	}()
	return done
}

func mqttPublishShard(workers int) func(hub.Event) int {
	if workers == 1 {
		return nil
	}
	seed := maphash.MakeSeed()
	return func(event hub.Event) int {
		var key string
		switch event.Kind {
		case hub.EventLocation:
			key = event.ProviderID
			if location, ok := event.Payload.(hub.LocationEnvelope); ok {
				key = location.Location.ProviderId + "\x00" + location.Location.Source
			}
		case hub.EventTrackableMotion:
			key = event.TrackableID
			if motion, ok := event.Payload.(hub.TrackableMotionEnvelope); ok {
				key = motion.Motion.Id
			}
		default:
			// Keep discrete events out of the queues carrying position updates.
			return workers - 1
		}
		return int(maphash.String(seed, key) % uint64(workers-1))
	}
}

func firstNonWhitespaceByte(payload []byte) byte {
	for _, b := range payload {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return b
		}
	}
	return 0
}
