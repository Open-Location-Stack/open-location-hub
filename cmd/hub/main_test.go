package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/config"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/formation-res/open-location-hub/internal/hubmeta"
	"github.com/formation-res/open-location-hub/internal/mqtt"
	"github.com/formation-res/open-location-hub/internal/rpc"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"go.uber.org/zap"
)

func TestRunStartsAndShutsDownServerGracefully(t *testing.T) {
	t.Parallel()

	rt := stubRuntimeForTest(t)

	fakeMQTTClient := &fakeRuntimeMQTT{}
	probeDone := make(chan error, 1)
	server := &fakeHTTPServer{
		onListen: func(handler http.Handler) {
			if !waitForGatewayStatus(t.Context(), handler, "/readyz", http.StatusOK) {
				probeDone <- errors.New("gateway did not become ready")
				return
			}
			healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			healthRec := httptest.NewRecorder()
			handler.ServeHTTP(healthRec, healthReq)
			if healthRec.Code != http.StatusOK || strings.TrimSpace(healthRec.Body.String()) != "ok" {
				probeDone <- errors.New("health endpoint not wired correctly")
				return
			}

			dropsReq := httptest.NewRequest(http.MethodGet, "/debug/runtime/drops", nil)
			dropsRec := httptest.NewRecorder()
			handler.ServeHTTP(dropsRec, dropsReq)
			if dropsRec.Code != http.StatusOK {
				probeDone <- errors.New("runtime drops endpoint not wired correctly")
				return
			}
			var snapshot hub.RuntimeStatsSnapshot
			if err := json.Unmarshal(dropsRec.Body.Bytes(), &snapshot); err != nil {
				probeDone <- err
				return
			}
			if snapshot.EventBusDrops != 0 || snapshot.NativeQueueDrops != 0 || snapshot.DecisionQueueDrops != 0 || snapshot.WebSocketOutboundDrops != 0 {
				probeDone <- errors.New("unexpected non-zero runtime drop counters")
				return
			}

			pprofReq := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
			pprofRec := httptest.NewRecorder()
			handler.ServeHTTP(pprofRec, pprofReq)
			if pprofRec.Code != http.StatusNotFound {
				probeDone <- errors.New("pprof endpoint should be disabled by default")
				return
			}
			probeDone <- nil
		},
	}

	rt.newMQTT = func(context.Context, *zap.Logger, string, mqtt.HandlerConfig) (mqttRuntimeClient, error) {
		return fakeMQTTClient, nil
	}
	rt.newHTTPServer = func(_ string, handler http.Handler) httpServer {
		server.handler = handler
		return server
	}
	rt.newEventBus = func() *hub.EventBus { return nil }
	rt.newService = func(context.Context, *zap.Logger, sqlcgen.Querier, *hub.EventBus, hub.Config) (*hub.Service, error) {
		return &hub.Service{}, nil
	}
	rt.newRPCBridge = func(*zap.Logger, rpc.Publisher, rpc.Config) (rpcRuntimeBridge, error) {
		return fakeRuntimeRPCBridge{}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runWithRuntime(ctx, rt)
	}()

	select {
	case err := <-probeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for health probe")
	}

	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for run to exit")
	}

	if !fakeMQTTClient.subscribed(mqtt.TopicLocationPubWildcard()) {
		t.Fatalf("expected location subscription %q", mqtt.TopicLocationPubWildcard())
	}
	if !fakeMQTTClient.subscribed(mqtt.TopicProximityWildcard()) {
		t.Fatalf("expected proximity subscription %q", mqtt.TopicProximityWildcard())
	}
	if !server.shutdownCalled {
		t.Fatal("expected graceful shutdown")
	}
}

func TestFirstNonWhitespaceByte(t *testing.T) {
	t.Parallel()

	if got := firstNonWhitespaceByte([]byte(" \n\t[{")); got != '[' {
		t.Fatalf("unexpected array prefix: %q", got)
	}
	if got := firstNonWhitespaceByte([]byte("\r\n {")); got != '{' {
		t.Fatalf("unexpected object prefix: %q", got)
	}
	if got := firstNonWhitespaceByte([]byte(" \n\t")); got != 0 {
		t.Fatalf("expected zero for whitespace-only payload, got %q", got)
	}
}

func TestRunRegistersPprofRoutesWhenEnabled(t *testing.T) {
	t.Parallel()

	rt := stubRuntimeForTest(t)
	rt.loadConfig = func() (config.Config, error) {
		cfg, err := stubRuntimeForTest(t).loadConfig()
		if err != nil {
			return config.Config{}, err
		}
		cfg.PPROFEnabled = true
		cfg.PPROFMutexProfileFraction = 1
		cfg.PPROFBlockProfileRate = 1
		return cfg, nil
	}

	fakeMQTTClient := &fakeRuntimeMQTT{}
	probeDone := make(chan error, 1)
	server := &fakeHTTPServer{
		onListen: func(handler http.Handler) {
			if !waitForGatewayStatus(t.Context(), handler, "/readyz", http.StatusOK) {
				probeDone <- errors.New("gateway did not become ready")
				return
			}
			pprofReq := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
			pprofRec := httptest.NewRecorder()
			handler.ServeHTTP(pprofRec, pprofReq)
			if pprofRec.Code != http.StatusOK {
				probeDone <- errors.New("pprof index endpoint not wired correctly")
				return
			}
			probeDone <- nil
		},
	}
	rt.newMQTT = func(context.Context, *zap.Logger, string, mqtt.HandlerConfig) (mqttRuntimeClient, error) {
		return fakeMQTTClient, nil
	}
	rt.newHTTPServer = func(_ string, handler http.Handler) httpServer {
		server.handler = handler
		return server
	}
	rt.newEventBus = func() *hub.EventBus { return nil }
	rt.newService = func(context.Context, *zap.Logger, sqlcgen.Querier, *hub.EventBus, hub.Config) (*hub.Service, error) {
		return &hub.Service{}, nil
	}
	rt.newRPCBridge = func(*zap.Logger, rpc.Publisher, rpc.Config) (rpcRuntimeBridge, error) {
		return fakeRuntimeRPCBridge{}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runWithRuntime(ctx, rt)
	}()

	select {
	case err := <-probeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for pprof probe")
	}

	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("run returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for run to exit")
	}
}

func TestRunReturnsMQTTSubscriptionFailure(t *testing.T) {
	t.Parallel()

	rt := stubRuntimeForTest(t)

	wantErr := errors.New("subscribe failed")
	rt.newMQTT = func(context.Context, *zap.Logger, string, mqtt.HandlerConfig) (mqttRuntimeClient, error) {
		return &fakeRuntimeMQTT{subscribeErrByFilter: map[string]error{
			mqtt.TopicProximityWildcard(): wantErr,
		}}, nil
	}
	rt.newEventBus = func() *hub.EventBus { return nil }
	rt.newService = func(context.Context, *zap.Logger, sqlcgen.Querier, *hub.EventBus, hub.Config) (*hub.Service, error) {
		return &hub.Service{}, nil
	}
	rt.newRPCBridge = func(*zap.Logger, rpc.Publisher, rpc.Config) (rpcRuntimeBridge, error) {
		return fakeRuntimeRPCBridge{}, nil
	}

	err := runWithRuntime(context.Background(), rt)
	if err == nil || !strings.Contains(err.Error(), "mqtt proximity subscription failed: subscribe failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestGatewayStartsWhileDependencyIsUnreachable(t *testing.T) {
	t.Parallel()
	rt := stubRuntimeForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstAttempt := make(chan struct{})
	restore := make(chan struct{})
	openQueries := rt.openQueries
	rt.openQueries = func(ctx context.Context, dsn string) (sqlcgen.Querier, runtimeCloser, error) {
		select {
		case <-firstAttempt:
		default:
			close(firstAttempt)
			return nil, nil, syscall.ECONNREFUSED
		}
		select {
		case <-restore:
			return openQueries(ctx, dsn)
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	listening := make(chan http.Handler, 1)
	rt.newHTTPServer = func(_ string, handler http.Handler) httpServer {
		return &fakeHTTPServer{handler: handler, onListen: func(handler http.Handler) { listening <- handler }}
	}
	finished := make(chan error, 1)
	go func() { finished <- runWithRuntime(ctx, rt) }()
	var gateway http.Handler
	select {
	case gateway = <-listening:
	case <-ctx.Done():
		t.Fatal("gateway did not start while the dependency was unavailable")
	}
	if status := gatewayStatus(gateway, "/healthz"); status != http.StatusOK {
		t.Fatalf("liveness during startup: %d", status)
	}
	if status := gatewayStatus(gateway, "/readyz"); status != http.StatusServiceUnavailable {
		t.Fatalf("readiness during startup: %d", status)
	}
	if status := gatewayStatus(gateway, "/v2/ws/socket"); status != http.StatusServiceUnavailable {
		t.Fatalf("websocket status during startup: %d", status)
	}
	close(restore)
	if !waitForGatewayStatus(ctx, gateway, "/readyz", http.StatusOK) {
		t.Fatal("gateway did not recover")
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func gatewayStatus(handler http.Handler, path string) int {
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder.Code
}

func waitForGatewayStatus(ctx context.Context, handler http.Handler, path string, expected int) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if gatewayStatus(handler, path) == expected {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

func TestRunEventPublisherPublishesEvents(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	events := make(chan hub.Event, 1)
	donePublishing := make(chan struct{}, 1)
	var (
		mu        sync.Mutex
		published []hub.Event
	)

	done := runEventPublisher(ctx, zap.NewNop(), []<-chan hub.Event{events}, func(_ context.Context, event hub.Event) error {
		mu.Lock()
		published = append(published, event)
		mu.Unlock()
		donePublishing <- struct{}{}
		return nil
	})

	expected := hub.Event{Kind: hub.EventLocation, ProviderID: "provider-1"}
	events <- expected

	select {
	case <-donePublishing:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for event publication")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for publisher shutdown")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(published) != 1 {
		t.Fatalf("expected 1 published event, got %d", len(published))
	}
	if published[0].Kind != expected.Kind || published[0].ProviderID != expected.ProviderID {
		t.Fatalf("published event mismatch: got %+v want %+v", published[0], expected)
	}
}

func TestRunEventPublisherStopsOnCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	events := make(chan hub.Event)

	done := runEventPublisher(ctx, zap.NewNop(), []<-chan hub.Event{events}, func(_ context.Context, event hub.Event) error {
		t.Fatalf("unexpected published event: %+v", event)
		return nil
	})

	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for publisher shutdown after context cancellation")
	}
}

func TestRunEventPublisherPreservesTrackableOrder(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	const count = 64
	bus := hub.NewEventBus()
	channels, unsubscribe := bus.SubscribeSharded(hub.EventSubscriberMQTT, count, 16, mqttPublishShard(16))
	defer unsubscribe()
	var published []time.Time
	done := runEventPublisher(ctx, zap.NewNop(), channels, func(_ context.Context, event hub.Event) error {
		published = append(published, event.EventTime)
		return nil
	})
	for i := range count {
		bus.Emit(hub.Event{
			Kind:      hub.EventTrackableMotion,
			EventTime: time.Unix(int64(i), 0),
			Payload:   hub.TrackableMotionEnvelope{Motion: gen.TrackableMotion{Id: "asset"}},
		})
	}
	unsubscribe()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("timed out draining MQTT events")
	}
	if len(published) != count {
		t.Fatalf("published %d of %d events", len(published), count)
	}
	for i, timestamp := range published {
		if !timestamp.Equal(time.Unix(int64(i), 0)) {
			t.Fatalf("event %d published out of order at %s", i, timestamp)
		}
	}
}

func TestMQTTPublishShardsDistributeProviderSources(t *testing.T) {
	const workers = 16
	shardFor := mqttPublishShard(workers)
	used := make(map[int]bool)
	for i := range 100 {
		event := hub.Event{Kind: hub.EventLocation, Payload: hub.LocationEnvelope{Location: gen.Location{ProviderId: "provider", Source: strconv.Itoa(i)}}}
		shard := shardFor(event)
		if shard == workers-1 || shard != shardFor(event) {
			t.Fatalf("invalid or unstable shard %d for source %d", shard, i)
		}
		used[shard] = true
	}
	if len(used) < 2 || shardFor(hub.Event{Kind: hub.EventFenceEvent}) != workers-1 {
		t.Fatal("provider sources or fence events were not isolated across workers")
	}
}

func stubRuntimeForTest(t *testing.T) runtimeDeps {
	t.Helper()

	return runtimeDeps{
		loadConfig: func() (config.Config, error) {
			return config.Config{
				HTTPListenAddr:                       ":0",
				HTTPRequestBodyLimitBytes:            1024,
				LogLevel:                             "info",
				HubID:                                "4f630dd4-e5f2-4398-9970-c63cad9bc109",
				HubLabel:                             "hub-test",
				PostgresURL:                          "postgres://test",
				MQTTBrokerURL:                        "tcp://localhost:1883",
				WebSocketWriteTimeout:                time.Second,
				WebSocketOutboundBuffer:              2,
				StateLocationTTL:                     time.Minute,
				StateProximityTTL:                    time.Minute,
				StateDedupTTL:                        time.Minute,
				MetadataReconcileInterval:            time.Minute,
				RPCTimeout:                           time.Second,
				RPCAnnouncementInterval:              time.Minute,
				RPCHandlerID:                         "hub-test",
				CollisionStateTTL:                    time.Minute,
				ProximityResolutionExitGraceDuration: time.Second,
				ProximityResolutionPositionMode:      "zone_position",
				ProximityResolutionStaleStateTTL:     time.Minute,
				Auth: config.AuthConfig{
					Enabled: false,
					Mode:    "none",
				},
			}, nil
		},
		newLogger: func(string) (*zap.Logger, func(), error) {
			return zap.NewNop(), func() {}, nil
		},
		openQueries: func(context.Context, string) (sqlcgen.Querier, runtimeCloser, error) {
			return nil, runtimeCloserFunc(func() error { return nil }), nil
		},
		newMQTT: func(context.Context, *zap.Logger, string, mqtt.HandlerConfig) (mqttRuntimeClient, error) {
			return &fakeRuntimeMQTT{}, nil
		},
		newAuthenticator: func(context.Context, config.AuthConfig) (auth.Authenticator, error) {
			return fakeAuthenticator{}, nil
		},
		loadRegistry: func(string) (*auth.Registry, error) {
			return nil, nil
		},
		resolveHubMetadata: func(context.Context, sqlcgen.Querier, config.Config) (hubmeta.Metadata, error) {
			return hubmeta.Metadata{HubID: "4f630dd4-e5f2-4398-9970-c63cad9bc109", Label: "hub-test"}, nil
		},
		newEventBus: func() *hub.EventBus { return nil },
		newService: func(context.Context, *zap.Logger, sqlcgen.Querier, *hub.EventBus, hub.Config) (*hub.Service, error) {
			return &hub.Service{}, nil
		},
		eventPublisherHandle: func(mqttRuntimeClient) func(context.Context, hub.Event) error {
			return func(context.Context, hub.Event) error { return nil }
		},
		newRPCBridge: func(*zap.Logger, rpc.Publisher, rpc.Config) (rpcRuntimeBridge, error) {
			return fakeRuntimeRPCBridge{}, nil
		},
		newHTTPServer: func(_ string, handler http.Handler) httpServer {
			return &fakeHTTPServer{handler: handler}
		},
	}
}

func TestRunReturnsHubMetadataBootstrapFailure(t *testing.T) {
	t.Parallel()

	rt := stubRuntimeForTest(t)
	rt.resolveHubMetadata = func(context.Context, sqlcgen.Querier, config.Config) (hubmeta.Metadata, error) {
		return hubmeta.Metadata{}, errors.New("mismatch")
	}

	err := runWithRuntime(context.Background(), rt)
	if err == nil || !strings.Contains(err.Error(), "hub metadata init failed: mismatch") {
		t.Fatalf("unexpected error: %v", err)
	}
}

type fakeRuntimeMQTT struct {
	mu                   sync.Mutex
	filters              []string
	subscribeErrByFilter map[string]error
}

func (f *fakeRuntimeMQTT) PublishJSON(context.Context, string, any, bool) error { return nil }
func (f *fakeRuntimeMQTT) Subscribe(filter string, handler mqtt.MessageHandler) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, filter)
	if handler == nil {
		return errors.New("missing handler")
	}
	return f.subscribeErrByFilter[filter]
}
func (f *fakeRuntimeMQTT) AddOnConnectListener(func(context.Context)) {}
func (f *fakeRuntimeMQTT) Close() error                               { return nil }
func (f *fakeRuntimeMQTT) subscribed(filter string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, candidate := range f.filters {
		if candidate == filter {
			return true
		}
	}
	return false
}

type fakeRuntimeRPCBridge struct{}

func (fakeRuntimeRPCBridge) AvailableMethods(context.Context) (gen.RpcAvailableMethods, error) {
	return nil, nil
}
func (fakeRuntimeRPCBridge) Invoke(context.Context, gen.JsonRpcRequest) (json.RawMessage, bool, error) {
	return nil, false, nil
}
func (fakeRuntimeRPCBridge) Close() error { return nil }

type fakeAuthenticator struct{}

func (fakeAuthenticator) Authenticate(context.Context, string) (*auth.Principal, error) {
	return &auth.Principal{}, nil
}

type fakeHTTPServer struct {
	onListen       func(http.Handler)
	handler        http.Handler
	shutdown       chan struct{}
	initShutdown   sync.Once
	shutdownCalled bool
}

func (f *fakeHTTPServer) ListenAndServe() error {
	f.initShutdown.Do(func() { f.shutdown = make(chan struct{}) })
	if f.onListen != nil {
		f.onListen(f.handler)
	}
	<-f.shutdown
	return http.ErrServerClosed
}

func (f *fakeHTTPServer) Shutdown(context.Context) error {
	f.shutdownCalled = true
	f.initShutdown.Do(func() { f.shutdown = make(chan struct{}) })
	close(f.shutdown)
	return nil
}
