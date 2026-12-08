package hub

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/ids"
	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/formation-res/open-location-hub/internal/locating"
	"github.com/formation-res/open-location-hub/internal/observability"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/formation-res/open-location-hub/internal/transform"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
)

// Config controls ingest deduplication, TTLs, and proximity resolution
// behavior.
type Config struct {
	HubID                                 string
	ExplicitTrackableProviders            ingest.ExplicitTrackableProviders
	AppendObservations                    func(context.Context, []ingest.Observation) error
	LocationTTL                           time.Duration
	ProximityTTL                          time.Duration
	DedupTTL                              time.Duration
	NativeLocationBuffer                  int
	DerivedLocationBuffer                 int
	ProximityResolutionEntryConfidenceMin float64
	ProximityResolutionExitGraceDuration  time.Duration
	ProximityResolutionBoundaryGrace      float64
	ProximityResolutionMinDwellDuration   time.Duration
	ProximityResolutionPositionMode       string
	ProximityResolutionFallbackRadius     float64
	ProximityResolutionStaleStateTTL      time.Duration
	MetadataReconcileInterval             time.Duration
	CollisionsEnabled                     bool
	CollisionStateTTL                     time.Duration
	KalmanFilterEnabled                   bool
	KalmanLocationMaxPoints               int
	KalmanLocationMaxAge                  time.Duration
	KalmanEmitMaxFrequencyHz              float64
}

// Service implements the hub's CRUD and ingest behavior over storage, cache,
// and publish dependencies.
type Service struct {
	eventTimerInit sync.Once
	eventTimers    *deadlineScheduler
	fenceLocks     [64]sync.Mutex
	collisionMu    sync.Mutex

	logger            *zap.Logger
	queries           sqlcgen.Querier
	bus               *EventBus
	cfg               Config
	now               func() time.Time
	crsTransformer    *transform.CRSTransformer
	transformCache    *transform.Cache
	metadata          *MetadataCache
	state             *ProcessingState
	stats             *RuntimeStats
	telemetryRuntime  *observability.Runtime
	nativeQueue       derivedLocationSubmitter
	derivedQueue      derivedLocationSubmitter
	collisionQueue    collisionWorkSubmitter
	decisionStage     decisionLocationStage
	locatingRuleCache sync.Map
	selectionLocks    [64]sync.Mutex
}

// HTTPError represents an API error that should be rendered with a specific
// status code and error body.
type HTTPError struct {
	Status  int
	Type    string
	Message string
	Details []string
}

func (e *HTTPError) Error() string {
	return e.Message
}

// Start launches background maintenance loops for transient state sweeping and
// metadata reconciliation.
func (s *Service) Start(ctx context.Context) {
	if s == nil {
		return
	}
	_ = s.telemetry().RegisterRuntimeMetricsSource(s.stats)
	s.processingState().StartSweeper(ctx, time.Second)
	if s.cfg.AppendObservations == nil {
		go s.eventScheduler().run(ctx)
		if s.nativeQueue == nil {
			s.nativeQueue = startDerivedLocationProcessor(ctx, s, s.cfg.NativeLocationBuffer, "native location queue", s.stats.IncNativeQueueDrops, s.processNativeLocation)
		}
		if s.derivedQueue == nil {
			s.derivedQueue = startShardedDerivedLocationProcessor(ctx, s, s.cfg.DerivedLocationBuffer, decisionWorkerCount(), "decision location queue", s.stats.IncDecisionQueueDrops, s.processDecisionLocation)
		}
		if s.cfg.CollisionsEnabled && s.collisionQueue == nil {
			s.collisionQueue = startCollisionMotionProcessor(ctx, s, s.cfg.DerivedLocationBuffer)
		}
	}
	if s.metadata == nil || s.queries == nil {
		return
	}
	ticker := time.NewTicker(s.cfg.MetadataReconcileInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reconcileCtx, span := s.telemetry().StartSpan(observability.WithIngestTransport(ctx, "internal"), "hub.metadata.reconcile")
				start := time.Now()
				err := s.reconcileMetadata(reconcileCtx)
				s.telemetry().RecordProcessingDuration(reconcileCtx, "metadata_reconcile", "metadata", time.Since(start))
				if err != nil {
					span.RecordError(err)
					s.telemetry().RecordDependencyEvent(reconcileCtx, "metadata", "reconcile", "failure")
					if s.logger != nil {
						s.logger.Warn("metadata reconcile failed", zap.Any("context", reconcileCtx), zap.Error(err))
					}
				} else {
					s.telemetry().RecordDependencyEvent(reconcileCtx, "metadata", "reconcile", "success")
				}
				span.End()
			}
		}
	}()
}

// New constructs a Service with the configured dependencies and eagerly loads
// the in-memory metadata snapshot required by the hot path.
func New(logger *zap.Logger, queries sqlcgen.Querier, bus *EventBus, cfg Config) (*Service, error) {
	return NewWithContext(context.Background(), logger, queries, bus, cfg)
}

// NewWithContext constructs a Service with a cancellable metadata load. The
// context for ongoing service work is supplied separately to Start.
func NewWithContext(ctx context.Context, logger *zap.Logger, queries sqlcgen.Querier, bus *EventBus, cfg Config) (*Service, error) {
	if logger == nil {
		logger = zap.NewNop()
	}
	if cfg.MetadataReconcileInterval <= 0 {
		cfg.MetadataReconcileInterval = 30 * time.Second
	}
	if cfg.NativeLocationBuffer <= 0 {
		cfg.NativeLocationBuffer = 2048
	}
	if cfg.DerivedLocationBuffer <= 0 {
		cfg.DerivedLocationBuffer = 1024
	}
	metadata, err := NewMetadataCache(ctx, queries)
	if err != nil {
		return nil, err
	}
	nowFn := time.Now
	service := &Service{
		logger:           logger,
		queries:          queries,
		bus:              bus,
		cfg:              cfg,
		now:              nowFn,
		crsTransformer:   transform.NewCRSTransformer(),
		transformCache:   transform.NewCache(),
		metadata:         metadata,
		state:            NewProcessingState(nowFn),
		stats:            runtimeStatsFromBus(bus),
		telemetryRuntime: observability.Global(),
		decisionStage:    passthroughDecisionStage{},
	}
	if cfg.KalmanFilterEnabled {
		service.decisionStage = newKalmanDecisionStage(service.state, cfg, nowFn)
	}
	return service, nil
}

func runtimeStatsFromBus(bus *EventBus) *RuntimeStats {
	if bus != nil && bus.Stats() != nil {
		return bus.Stats()
	}
	return newRuntimeStats()
}

type proximityResolutionPolicy struct {
	EntryConfidenceMin float64
	ExitGraceDuration  time.Duration
	BoundaryGrace      float64
	MinDwellDuration   time.Duration
	PositionMode       string
	FallbackRadius     float64
	StaleStateTTL      time.Duration
}

type proximityResolutionOverrides struct {
	EntryConfidenceMin *float64
	ExitGraceDuration  *time.Duration
	BoundaryGrace      *float64
	MinDwellDuration   *time.Duration
	PositionMode       *string
	FallbackRadius     *float64
	StaleStateTTL      *time.Duration
}

type proximityResolutionState struct {
	ResolvedZoneID   string    `json:"resolved_zone_id"`
	EnteredAt        time.Time `json:"entered_at"`
	LastConfirmedAt  time.Time `json:"last_confirmed_at"`
	LastEmittedAt    time.Time `json:"last_emitted_at"`
	LastCandidateID  string    `json:"last_candidate_id,omitempty"`
	LastCandidateAt  time.Time `json:"last_candidate_at,omitempty"`
	ResolutionMethod string    `json:"resolution_method,omitempty"`
}

type resolvedProximity struct {
	Zone   gen.Zone
	Policy proximityResolutionPolicy
	State  proximityResolutionState
	Sticky bool
}

type fenceExitPolicy struct {
	FenceTimeout           time.Duration
	ExitTolerance          float64
	ToleranceTimeout       time.Duration
	ToleranceTimeoutActive bool
	ExitDelay              time.Duration
}

type fenceContainment struct {
	Inside          bool
	OutsideDistance float64
}

func (s *Service) processingState() *ProcessingState {
	if s.state == nil {
		s.state = NewProcessingState(s.now)
	}
	return s.state
}

func (s *Service) telemetry() *observability.Runtime {
	if s == nil || s.telemetryRuntime == nil {
		return observability.Global()
	}
	return s.telemetryRuntime
}

// RuntimeStatsSnapshot returns the current overload and queue diagnostics.
func (s *Service) RuntimeStatsSnapshot() RuntimeStatsSnapshot {
	if s == nil || s.stats == nil {
		return RuntimeStatsSnapshot{}
	}
	return s.stats.Snapshot()
}

func (s *Service) metadataCache() *MetadataCache {
	return s.metadata
}

func (s *Service) reconcileMetadata(ctx context.Context) error {
	if s.metadata == nil {
		return nil
	}
	changes, err := s.metadata.Reconcile(ctx, s.now().UTC())
	if err != nil {
		return err
	}
	for _, change := range changes {
		if change.Type == metadataTypeZone {
			s.invalidateZoneTransform(change.ID)
		}
		if change.Operation == metadataOperationDelete {
			switch change.Type {
			case metadataTypeFence:
				s.clearFenceRuntime(change.ID)
			case metadataTypeTrackable:
				lock := s.trackableSelectionLock(change.ID)
				lock.Lock()
				s.clearTrackableRuntime(change.ID)
				lock.Unlock()
			case metadataTypeLocationProvider:
				s.deleteProviderState(ctx, change.ID)
			}
		}
		s.emitMetadataChange(change)
	}
	return nil
}

func (s *Service) emitMetadataChange(change MetadataChange) {
	if s.bus == nil {
		return
	}
	event, err := newEvent(EventMetadataChange, ScopeMetadata, change.Timestamp, "", "", "", s.cfg.HubID, change)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("metadata change emit failed", zap.Error(err), zap.String("id", change.ID), zap.String("type", change.Type))
		}
		return
	}
	s.bus.Emit(event)
}

func (s *Service) emitMetadataDelete(kind, id string, owner pgtype.Text) {
	change := MetadataChange{ID: id, Type: kind, Operation: metadataOperationDelete, Timestamp: s.now().UTC()}
	if owner.Valid {
		change.deletedWorkspace = owner.String
	}
	s.emitMetadataChange(change)
}

// ListZones returns zones visible to the caller's workspace, if bound.
func (s *Service) ListZones(ctx context.Context) ([]gen.Zone, error) {
	var items []sqlcgen.Zone
	var err error
	if workspace := geometryWorkspaceID(ctx); workspace.Valid {
		items, err = s.queries.ListWorkspaceZones(ctx, workspace)
	} else if cache := s.metadataCache(); cache != nil {
		return cache.ListZones(), nil
	} else {
		items, err = s.queries.ListZones(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]gen.Zone, 0, len(items))
	for _, item := range items {
		zone, err := decodePayload[gen.Zone](item.Payload)
		if err != nil {
			return nil, err
		}
		out = append(out, zone)
	}
	return out, nil
}

// CreateZone validates and stores a new zone for the caller's workspace, if bound.
func (s *Service) CreateZone(ctx context.Context, body json.RawMessage) (gen.Zone, error) {
	zone, payload, err := normalizeZone(body, uuid.Nil)
	if err != nil {
		return gen.Zone{}, err
	}
	workspace := geometryWorkspaceID(ctx)
	var row sqlcgen.Zone
	err = s.writeGeometryWithReceipt(ctx, metadataTypeZone, zone.Id, false, func(queries sqlcgen.Querier) ([]byte, error) {
		var writeErr error
		row, writeErr = queries.CreateZone(ctx, sqlcgen.CreateZoneParams{
			ID:          uuidParam(zone.Id),
			Type:        zone.Type,
			ForeignID:   textParam(zone.ForeignId),
			Payload:     payload,
			WorkspaceID: workspace,
		})
		return row.Payload, writeErr
	})
	if err != nil {
		return gen.Zone{}, geometryWriteError(workspace, err)
	}
	zone, err = decodePayload[gen.Zone](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertZone(zone, payloadSignature(row.Payload), row.WorkspaceID.Valid)
		}
		s.invalidateZoneTransform(zone.Id.String())
		s.emitMetadataChange(MetadataChange{
			ID:        zone.Id.String(),
			Type:      metadataTypeZone,
			Operation: metadataOperationCreate,
			Timestamp: s.now().UTC(),
		})
	}
	return zone, err
}

// GetZone returns a single zone visible to the caller's workspace, if bound.
func (s *Service) GetZone(ctx context.Context, id openapi_types.UUID) (gen.Zone, error) {
	var row sqlcgen.Zone
	var err error
	if workspace := geometryWorkspaceID(ctx); workspace.Valid {
		row, err = s.queries.GetWorkspaceZone(ctx, sqlcgen.GetWorkspaceZoneParams{WorkspaceID: workspace, ID: uuidParam(id)})
	} else if cache := s.metadataCache(); cache != nil {
		if zone, ok := cache.ZoneByID(id.String()); ok {
			return zone, nil
		}
		return gen.Zone{}, notFound("zone not found")
	} else {
		row, err = s.queries.GetZone(ctx, uuidParam(id))
	}
	if err != nil {
		return gen.Zone{}, translateDBError(err)
	}
	return decodePayload[gen.Zone](row.Payload)
}

// UpdateZone replaces a zone document visible to the caller's workspace, if bound.
func (s *Service) UpdateZone(ctx context.Context, id openapi_types.UUID, body json.RawMessage) (gen.Zone, error) {
	zone, payload, err := normalizeZone(body, uuid.UUID(id))
	if err != nil {
		return gen.Zone{}, err
	}
	var row sqlcgen.Zone
	workspace := geometryWorkspaceID(ctx)
	expected := expectedGeometryForeignID(ctx)
	if expected.Valid && (zone.ForeignId == nil || *zone.ForeignId != expected.String) {
		return gen.Zone{}, badRequest("body foreign_id must match the expected foreign ID")
	}
	err = s.writeGeometryWithReceipt(ctx, metadataTypeZone, id, false, func(queries sqlcgen.Querier) ([]byte, error) {
		var writeErr error
		if workspace.Valid {
			row, writeErr = queries.UpdateWorkspaceZone(ctx, sqlcgen.UpdateWorkspaceZoneParams{
				WorkspaceID: workspace, ID: uuidParam(id), Type: zone.Type, ForeignID: textParam(zone.ForeignId), Payload: payload,
				ExpectedForeignID: expected,
			})
		} else {
			row, writeErr = queries.UpdateZone(ctx, sqlcgen.UpdateZoneParams{
				ID: uuidParam(id), Type: zone.Type, ForeignID: textParam(zone.ForeignId), Payload: payload,
			})
		}
		return row.Payload, writeErr
	})
	if err != nil {
		return gen.Zone{}, geometryWriteError(workspace, err)
	}
	zone, err = decodePayload[gen.Zone](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertZone(zone, payloadSignature(row.Payload), row.WorkspaceID.Valid)
		}
		s.invalidateZoneTransform(zone.Id.String())
		s.emitMetadataChange(MetadataChange{
			ID:        zone.Id.String(),
			Type:      metadataTypeZone,
			Operation: metadataOperationUpdate,
			Timestamp: s.now().UTC(),
		})
	}
	return zone, err
}

// DeleteZone removes a zone visible to the caller's workspace, if bound.
func (s *Service) DeleteZone(ctx context.Context, id openapi_types.UUID) error {
	var owner pgtype.Text
	workspace := geometryWorkspaceID(ctx)
	err := s.writeGeometryWithReceipt(ctx, metadataTypeZone, id, true, func(queries sqlcgen.Querier) ([]byte, error) {
		var writeErr error
		if workspace.Valid {
			owner, writeErr = queries.DeleteWorkspaceZone(ctx, sqlcgen.DeleteWorkspaceZoneParams{
				WorkspaceID: workspace, ID: uuidParam(id), ExpectedForeignID: expectedGeometryForeignID(ctx),
			})
		} else {
			owner, writeErr = queries.DeleteZone(ctx, uuidParam(id))
		}
		return nil, writeErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("zone not found")
	}
	if err != nil {
		return geometryWriteError(workspace, err)
	}
	if cache := s.metadataCache(); cache != nil {
		cache.DeleteZone(id)
	}
	s.invalidateZoneTransform(id.String())
	s.emitMetadataDelete(metadataTypeZone, id.String(), owner)
	return nil
}

// GetZoneCreateFence derives an approximate fence from an existing zone.
func (s *Service) GetZoneCreateFence(ctx context.Context, id openapi_types.UUID) (gen.Fence, error) {
	zone, err := s.GetZone(ctx, id)
	if err != nil {
		return gen.Fence{}, err
	}
	if zone.Position != nil {
		var region gen.Fence_Region
		if err := region.FromPoint(*zone.Position); err != nil {
			return gen.Fence{}, err
		}
		fence := gen.Fence{
			Id:     ids.NewUUID(),
			Region: region,
			Radius: zone.Radius,
			Name:   zone.Name,
		}
		epsg := gen.FenceElevationRefFloor
		fence.ElevationRef = &epsg
		if zone.Type != "rfid" && zone.Type != "ibeacon" {
			crs := "EPSG:4326"
			fence.Crs = &crs
		}
		return fence, nil
	}
	if zone.GroundControlPoints != nil && len(*zone.GroundControlPoints) >= 8 {
		ring := make([]gen.GeoJsonPosition, 0, len(*zone.GroundControlPoints)+1)
		for i := 1; i < len(*zone.GroundControlPoints); i += 2 {
			local := (*zone.GroundControlPoints)[i]
			if len(local) != 2 {
				return gen.Fence{}, badRequest("zone ground_control_points contained invalid local coordinates")
			}
			var position gen.GeoJsonPosition
			if err := position.FromGeoJsonPosition2D(gen.GeoJsonPosition2D{float64(local[0]), float64(local[1])}); err != nil {
				return gen.Fence{}, err
			}
			ring = append(ring, position)
		}
		ring = append(ring, ring[0])
		polygon := gen.Polygon{
			Type:        "Polygon",
			Coordinates: [][]gen.GeoJsonPosition{ring},
		}
		var region gen.Fence_Region
		if err := region.FromPolygon(polygon); err != nil {
			return gen.Fence{}, err
		}
		fence := gen.Fence{
			Id:     ids.NewUUID(),
			Region: region,
			Name:   zone.Name,
		}
		localCRS := "local"
		fence.Crs = &localCRS
		elevationRef := gen.FenceElevationRefFloor
		fence.ElevationRef = &elevationRef
		zoneID := zone.Id.String()
		fence.ZoneId = &zoneID
		return fence, nil
	}
	return gen.Fence{}, badRequest("zone could not be approximated as a fence")
}

// PutZoneTransform transforms a point using a zone visible to the caller's workspace, if bound.
func (s *Service) PutZoneTransform(ctx context.Context, id openapi_types.UUID, body json.RawMessage) (map[string]any, error) {
	var request struct {
		Position gen.Point `json:"position"`
		Crs      string    `json:"crs"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, badRequest("invalid transform payload")
	}
	if request.Position.Type != "Point" {
		return nil, badRequest("transform payload requires a GeoJSON Point")
	}
	inputCRS := strings.TrimSpace(request.Crs)
	if inputCRS == "" {
		inputCRS = "local"
	}
	if inputCRS != "local" && inputCRS != "EPSG:4326" {
		return nil, badRequest("transform crs must be local or EPSG:4326")
	}
	var zone gen.Zone
	var err error
	if geometryWorkspaceID(ctx).Valid {
		zone, err = s.GetZone(ctx, id)
	} else {
		zone, err = s.zoneForLocationSource(ctx, gen.Location{Source: id.String()})
	}
	if err != nil {
		return nil, err
	}
	cache := s.transformCache
	if cache == nil {
		cache = transform.NewCache()
	}
	transformer, err := cache.Get(zone)
	if err != nil {
		return nil, err
	}
	var position gen.Point
	var outputCRS string
	if inputCRS == "local" {
		position, err = transformer.LocalToWGS84(request.Position)
		outputCRS = "EPSG:4326"
	} else {
		position, err = transformer.WGS84ToLocal(request.Position)
		outputCRS = "local"
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"position": position,
		"crs":      outputCRS,
		"source":   id.String(),
	}, nil
}

// ListProviders returns the location providers visible to the caller.
func (s *Service) ListProviders(ctx context.Context) ([]gen.LocationProvider, error) {
	if id, scoped := workspaceProviderID(ctx); scoped {
		row, err := s.queries.GetWorkspaceProvider(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return []gen.LocationProvider{}, nil
		}
		if err != nil {
			return nil, err
		}
		provider, err := decodePayload[gen.LocationProvider](row.Payload)
		if err != nil {
			return nil, err
		}
		provider.Id = row.ID
		return []gen.LocationProvider{provider}, nil
	}
	if cache := s.metadataCache(); cache != nil {
		return cache.ListProviders(), nil
	}
	items, err := s.queries.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]gen.LocationProvider, 0, len(items))
	for _, item := range items {
		provider, err := decodePayload[gen.LocationProvider](item.Payload)
		if err != nil {
			return nil, err
		}
		out = append(out, provider)
	}
	return out, nil
}

// CreateProvider validates and stores a new location provider.
func (s *Service) CreateProvider(ctx context.Context, body gen.LocationProviderWrite) (gen.LocationProvider, error) {
	var workspaceID pgtype.Text
	if id, scoped := workspaceProviderID(ctx); scoped {
		if body.Id != id {
			return gen.LocationProvider{}, &HTTPError{Status: 403, Type: "forbidden", Message: "provider is outside the caller's workspace"}
		}
		workspaceID = pgtype.Text{String: id, Valid: true}
	}
	provider, payload, err := normalizeProvider(body, "")
	if err != nil {
		return gen.LocationProvider{}, err
	}
	row, err := s.queries.CreateProvider(ctx, sqlcgen.CreateProviderParams{
		ID:          provider.Id,
		Type:        provider.Type,
		Name:        textParam(provider.Name),
		Payload:     payload,
		WorkspaceID: workspaceID,
	})
	if err != nil {
		return gen.LocationProvider{}, translateDBError(err)
	}
	item, err := decodePayload[gen.LocationProvider](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertProvider(item, payloadSignature(row.Payload))
		}
		s.emitMetadataChange(MetadataChange{
			ID:        item.Id,
			Type:      metadataTypeLocationProvider,
			Operation: metadataOperationCreate,
			Timestamp: s.now().UTC(),
		})
	}
	return item, err
}

// GetProvider returns a location provider by identifier.
func (s *Service) GetProvider(ctx context.Context, id string) (gen.LocationProvider, error) {
	if workspace, scoped := workspaceProviderID(ctx); scoped {
		if id != workspace {
			return gen.LocationProvider{}, notFound("provider not found")
		}
		row, err := s.queries.GetWorkspaceProvider(ctx, workspace)
		if err != nil {
			return gen.LocationProvider{}, translateDBError(err)
		}
		item, err := decodePayload[gen.LocationProvider](row.Payload)
		item.Id = row.ID
		return item, err
	}
	if cache := s.metadataCache(); cache != nil {
		if item, ok := cache.ProviderByID(id); ok {
			return item, nil
		}
		return gen.LocationProvider{}, notFound("provider not found")
	}
	row, err := s.queries.GetProvider(ctx, id)
	if err != nil {
		return gen.LocationProvider{}, translateDBError(err)
	}
	return decodePayload[gen.LocationProvider](row.Payload)
}

// UpdateProvider validates and replaces an existing location provider.
func (s *Service) UpdateProvider(ctx context.Context, id string, body gen.LocationProviderWrite) (gen.LocationProvider, error) {
	workspace, scoped := workspaceProviderID(ctx)
	if scoped && id != workspace {
		return gen.LocationProvider{}, notFound("provider not found")
	}
	provider, payload, err := normalizeProvider(body, id)
	if err != nil {
		return gen.LocationProvider{}, err
	}
	params := sqlcgen.UpdateProviderParams{
		ID:      id,
		Type:    provider.Type,
		Name:    textParam(provider.Name),
		Payload: payload,
	}
	var row sqlcgen.Provider
	if scoped {
		row, err = s.queries.UpdateWorkspaceProvider(ctx, sqlcgen.UpdateWorkspaceProviderParams(params))
	} else {
		row, err = s.queries.UpdateProvider(ctx, params)
	}
	if err != nil {
		return gen.LocationProvider{}, translateDBError(err)
	}
	item, err := decodePayload[gen.LocationProvider](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertProvider(item, payloadSignature(row.Payload))
		}
		s.emitMetadataChange(MetadataChange{
			ID:        item.Id,
			Type:      metadataTypeLocationProvider,
			Operation: metadataOperationUpdate,
			Timestamp: s.now().UTC(),
		})
	}
	return item, err
}

// DeleteProvider removes a location provider by identifier.
func (s *Service) DeleteProvider(ctx context.Context, id string) error {
	var owner pgtype.Text
	var err error
	if workspace, scoped := workspaceProviderID(ctx); scoped {
		if id != workspace {
			return notFound("provider not found")
		}
		owner, err = s.queries.DeleteWorkspaceProvider(ctx, workspace)
	} else {
		owner, err = s.queries.DeleteProvider(ctx, id)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("provider not found")
	}
	if err != nil {
		return translateDBError(err)
	}
	if cache := s.metadataCache(); cache != nil {
		cache.DeleteProvider(id)
	}
	s.deleteProviderState(ctx, id)
	s.emitMetadataDelete(metadataTypeLocationProvider, id, owner)
	return nil
}

// ListProviderLocations returns the active latest locations visible to the caller.
func (s *Service) ListProviderLocations(ctx context.Context) ([]gen.Location, error) {
	var locations []gen.Location
	if id, scoped := workspaceProviderID(ctx); scoped {
		exists, err := s.queries.WorkspaceProviderExists(ctx, id)
		if err != nil {
			return nil, err
		}
		if !exists {
			return []gen.Location{}, nil
		}
		locations = s.processingState().listLatestProviderLocations(id)
	} else {
		locations = s.processingState().ListLatestLocations()
	}
	sort.Slice(locations, func(i, j int) bool {
		return locationTime(locations[i]).After(locationTime(locations[j]))
	})
	return locations, nil
}

// GetProviderLocation returns the latest location known for a provider.
func (s *Service) GetProviderLocation(ctx context.Context, id string) (gen.Location, error) {
	if err := s.checkProviderLocationAccess(ctx, id); err != nil {
		return gen.Location{}, err
	}
	location, ok := s.processingState().GetLatestProviderLocation(id)
	if !ok {
		return gen.Location{}, notFound("provider location not found")
	}
	return location, nil
}

// PutProviderLocation validates and processes a single provider location update.
func (s *Service) PutProviderLocation(ctx context.Context, id string, location gen.Location) error {
	location.ProviderId = id
	return s.ProcessLocations(ctx, []gen.Location{location})
}

// DeleteProviderLocation clears the active latest location state for a provider.
func (s *Service) DeleteProviderLocation(ctx context.Context, id string) error {
	if err := s.checkProviderLocationAccess(ctx, id); err != nil {
		return err
	}
	removed := s.deleteProviderState(ctx, id)
	if !removed {
		return notFound("provider location not found")
	}
	return nil
}

// DeleteProviderLocations clears the latest location state of visible providers.
func (s *Service) DeleteProviderLocations(ctx context.Context) error {
	if id, scoped := workspaceProviderID(ctx); scoped {
		exists, err := s.queries.WorkspaceProviderExists(ctx, id)
		if exists {
			s.deleteProviderState(ctx, id)
		}
		return err
	}
	for _, location := range s.processingState().ListLatestLocations() {
		_ = s.deleteProviderState(context.Background(), location.ProviderId)
	}
	return nil
}

// PutProviderLocations validates and processes a batch of provider locations.
func (s *Service) PutProviderLocations(ctx context.Context, locations []gen.Location) error {
	return s.ProcessLocations(ctx, locations)
}

// PutProviderProximity validates and processes a single proximity update.
func (s *Service) PutProviderProximity(ctx context.Context, id string, proximity gen.Proximity) error {
	proximity.ProviderId = id
	return s.ProcessProximities(ctx, []gen.Proximity{proximity})
}

// PutProviderProximities validates and processes a batch of proximity updates.
func (s *Service) PutProviderProximities(ctx context.Context, proximities []gen.Proximity) error {
	return s.ProcessProximities(ctx, proximities)
}

// ListProviderFences returns the fences currently containing the provider's latest location.
func (s *Service) ListProviderFences(ctx context.Context, id string) ([]gen.Fence, error) {
	return s.ListProviderFencesQuery(ctx, id, false)
}

// ListTrackables returns the trackables the caller can access.
func (s *Service) ListTrackables(ctx context.Context) ([]gen.Trackable, error) {
	workspace := trackableWorkspace(ctx)
	if cache := s.metadataCache(); cache != nil && !workspace.Valid {
		return cache.ListTrackables(), nil
	}
	var items []sqlcgen.Trackable
	var err error
	if workspace.Valid {
		items, err = s.queries.ListWorkspaceTrackables(ctx, workspace)
	} else {
		items, err = s.queries.ListTrackables(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]gen.Trackable, 0, len(items))
	for _, item := range items {
		trackable, err := decodePayload[gen.Trackable](item.Payload)
		if err != nil {
			return nil, err
		}
		out = append(out, trackable)
	}
	return out, nil
}

// CreateTrackable validates and stores a new trackable.
func (s *Service) CreateTrackable(ctx context.Context, body gen.TrackableWrite) (gen.Trackable, error) {
	workspace := trackableWorkspace(ctx)
	if err := validateWorkspaceTrackableProviders(workspace, body.LocationProviders); err != nil {
		return gen.Trackable{}, err
	}
	trackable, payload, err := normalizeTrackable(body, uuid.Nil)
	if err != nil {
		return gen.Trackable{}, err
	}
	row, err := s.queries.CreateTrackable(ctx, sqlcgen.CreateTrackableParams{
		ID:          uuidParam(trackable.Id),
		Type:        string(trackable.Type),
		Name:        textParam(trackable.Name),
		Payload:     payload,
		WorkspaceID: workspace,
	})
	if err != nil {
		return gen.Trackable{}, translateDBError(err)
	}
	item, err := decodePayload[gen.Trackable](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertTrackable(item, payloadSignature(row.Payload))
		}
		s.emitMetadataChange(MetadataChange{
			ID:        item.Id.String(),
			Type:      metadataTypeTrackable,
			Operation: metadataOperationCreate,
			Timestamp: s.now().UTC(),
		})
	}
	return item, err
}

// GetTrackable returns a trackable by identifier.
func (s *Service) GetTrackable(ctx context.Context, id openapi_types.UUID) (gen.Trackable, error) {
	if workspace := trackableWorkspace(ctx); workspace.Valid {
		row, err := s.queries.GetWorkspaceTrackable(ctx, sqlcgen.GetWorkspaceTrackableParams{ID: uuidParam(id), WorkspaceID: workspace})
		if err != nil {
			return gen.Trackable{}, translateDBError(err)
		}
		return decodePayload[gen.Trackable](row.Payload)
	}
	if cache := s.metadataCache(); cache != nil {
		if item, ok := cache.TrackableByID(id.String()); ok {
			return item, nil
		}
		return gen.Trackable{}, notFound("trackable not found")
	}
	row, err := s.queries.GetTrackable(ctx, uuidParam(id))
	if err != nil {
		return gen.Trackable{}, translateDBError(err)
	}
	return decodePayload[gen.Trackable](row.Payload)
}

// UpdateTrackable validates and replaces an existing trackable.
func (s *Service) UpdateTrackable(ctx context.Context, id openapi_types.UUID, body gen.TrackableWrite) (gen.Trackable, error) {
	workspace := trackableWorkspace(ctx)
	if err := validateWorkspaceTrackableProviders(workspace, body.LocationProviders); err != nil {
		return gen.Trackable{}, err
	}
	trackable, payload, err := normalizeTrackable(body, uuid.UUID(id))
	if err != nil {
		return gen.Trackable{}, err
	}
	var row sqlcgen.Trackable
	if workspace.Valid {
		row, err = s.queries.UpdateWorkspaceTrackable(ctx, sqlcgen.UpdateWorkspaceTrackableParams{
			ID: uuidParam(id), Type: string(trackable.Type), Name: textParam(trackable.Name), Payload: payload, WorkspaceID: workspace,
		})
	} else {
		row, err = s.queries.UpdateTrackable(ctx, sqlcgen.UpdateTrackableParams{
			ID: uuidParam(id), Type: string(trackable.Type), Name: textParam(trackable.Name), Payload: payload,
		})
	}
	if err != nil {
		return gen.Trackable{}, translateDBError(err)
	}
	item, err := decodePayload[gen.Trackable](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertTrackable(item, payloadSignature(row.Payload))
		}
		s.emitMetadataChange(MetadataChange{
			ID:        item.Id.String(),
			Type:      metadataTypeTrackable,
			Operation: metadataOperationUpdate,
			Timestamp: s.now().UTC(),
		})
	}
	return item, err
}

// DeleteTrackable removes a trackable by identifier.
func (s *Service) DeleteTrackable(ctx context.Context, id openapi_types.UUID) error {
	var owner pgtype.Text
	var err error
	if workspace := trackableWorkspace(ctx); workspace.Valid {
		owner, err = s.queries.DeleteWorkspaceTrackable(ctx, sqlcgen.DeleteWorkspaceTrackableParams{ID: uuidParam(id), WorkspaceID: workspace})
	} else {
		owner, err = s.queries.DeleteTrackable(ctx, uuidParam(id))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("trackable not found")
	}
	if err != nil {
		return translateDBError(err)
	}
	if cache := s.metadataCache(); cache != nil {
		cache.DeleteTrackable(id)
	}
	lock := s.trackableSelectionLock(id.String())
	lock.Lock()
	s.clearTrackableRuntime(id.String())
	lock.Unlock()
	s.emitMetadataDelete(metadataTypeTrackable, id.String(), owner)
	return nil
}

// GetTrackableLocation returns the latest derived location known for a trackable.
func (s *Service) GetTrackableLocation(ctx context.Context, id openapi_types.UUID) (gen.Location, error) {
	if _, err := s.GetTrackable(ctx, id); err != nil {
		return gen.Location{}, err
	}
	location, ok := s.processingState().GetTrackableLocation(latestTrackableLocationKey(id.String()))
	if workspace := trackableWorkspace(ctx); !ok || (workspace.Valid && location.ProviderId != workspace.String) {
		return gen.Location{}, notFound("trackable location not found")
	}
	return location, nil
}

// ListTrackableLocations returns the latest provider locations associated to a trackable.
func (s *Service) ListTrackableLocations(ctx context.Context, id openapi_types.UUID) ([]gen.Location, error) {
	trackable, err := s.GetTrackable(ctx, id)
	if err != nil {
		return nil, err
	}
	filtered := s.processingState().listTrackableLocationCandidates(trackable, s.cfg.ExplicitTrackableProviders)
	if workspace := trackableWorkspace(ctx); workspace.Valid {
		filtered = slices.DeleteFunc(filtered, func(location gen.Location) bool { return location.ProviderId != workspace.String })
	}
	sort.Slice(filtered, func(i, j int) bool {
		return locationTime(filtered[i]).After(locationTime(filtered[j]))
	})
	return filtered, nil
}

// GetTrackableMotion returns the latest derived motion known for a trackable.
func (s *Service) GetTrackableMotion(ctx context.Context, id openapi_types.UUID) (gen.TrackableMotion, error) {
	if _, err := s.GetTrackable(ctx, id); err != nil {
		return gen.TrackableMotion{}, err
	}
	motion, ok := s.processingState().GetMotion(id.String())
	if workspace := trackableWorkspace(ctx); !ok || (workspace.Valid && motion.Location.ProviderId != workspace.String) {
		return gen.TrackableMotion{}, notFound("trackable motion not found")
	}
	return motion, nil
}

// ListTrackableMotions returns the active trackable motions the caller can access.
func (s *Service) ListTrackableMotions(ctx context.Context) ([]gen.TrackableMotion, error) {
	var motions []gen.TrackableMotion
	if workspace := trackableWorkspace(ctx); workspace.Valid {
		rows, err := s.queries.ListWorkspaceTrackables(ctx, workspace)
		if err != nil {
			return nil, err
		}
		motions = make([]gen.TrackableMotion, 0, len(rows))
		state := s.processingState()
		for _, row := range rows {
			if motion, ok := state.GetMotion(row.ID.String()); ok && motion.Location.ProviderId == workspace.String {
				motions = append(motions, motion)
			}
		}
	} else {
		motions = s.processingState().ListActiveMotions()
	}
	sort.Slice(motions, func(i, j int) bool {
		return locationTime(motions[i].Location).After(locationTime(motions[j].Location))
	})
	return motions, nil
}

// ListTrackableFences returns the fences currently containing the trackable.
func (s *Service) ListTrackableFences(ctx context.Context, id openapi_types.UUID) ([]gen.Fence, error) {
	if _, err := s.GetTrackable(ctx, id); err != nil {
		return nil, err
	}
	activeFenceIDs := s.processingState().ListInsideFences(id.String())
	if workspace := trackableWorkspace(ctx); workspace.Valid {
		return s.workspaceMembershipFences(ctx, workspace, activeFenceIDs)
	}
	fences := make([]gen.Fence, 0, len(activeFenceIDs))
	for _, fenceID := range activeFenceIDs {
		fence, ok := s.fenceByID(ctx, fenceID)
		if ok {
			fences = append(fences, fence)
		}
	}
	return fences, nil
}

// ListTrackableProviders returns the providers assigned to a trackable.
func (s *Service) ListTrackableProviders(ctx context.Context, id openapi_types.UUID) ([]gen.LocationProvider, error) {
	trackable, err := s.GetTrackable(ctx, id)
	if err != nil {
		return nil, err
	}
	providers := make([]gen.LocationProvider, 0, len(stringSliceValue(trackable.LocationProviders)))
	workspace := trackableWorkspace(ctx)
	for _, providerID := range stringSliceValue(trackable.LocationProviders) {
		if workspace.Valid && providerID != workspace.String {
			continue
		}
		provider, ok := s.providerByID(ctx, providerID)
		if ok {
			providers = append(providers, provider)
		}
	}
	return providers, nil
}

// ListFences returns fences visible to the caller's workspace, if bound.
func (s *Service) ListFences(ctx context.Context) ([]gen.Fence, error) {
	var items []sqlcgen.Fence
	var err error
	if workspace := geometryWorkspaceID(ctx); workspace.Valid {
		items, err = s.queries.ListWorkspaceFences(ctx, workspace)
	} else if cache := s.metadataCache(); cache != nil {
		return cache.ListFences(), nil
	} else {
		items, err = s.queries.ListFences(ctx)
	}
	if err != nil {
		return nil, err
	}
	out := make([]gen.Fence, 0, len(items))
	for _, item := range items {
		fence, err := decodePayload[gen.Fence](item.Payload)
		if err != nil {
			return nil, err
		}
		out = append(out, fence)
	}
	return out, nil
}

// CreateFence validates and stores a new fence for the caller's workspace, if bound.
func (s *Service) CreateFence(ctx context.Context, body json.RawMessage) (gen.Fence, error) {
	fence, payload, err := normalizeFence(body, uuid.Nil)
	if err != nil {
		return gen.Fence{}, err
	}
	workspace := geometryWorkspaceID(ctx)
	payload, err = s.canonicalWorkspaceFenceZone(ctx, workspace, fence, payload)
	if err != nil {
		return gen.Fence{}, err
	}
	var row sqlcgen.Fence
	err = s.writeGeometryWithReceipt(ctx, metadataTypeFence, fence.Id, false, func(queries sqlcgen.Querier) ([]byte, error) {
		var writeErr error
		row, writeErr = queries.CreateFence(ctx, sqlcgen.CreateFenceParams{
			ID:          uuidParam(fence.Id),
			Name:        textParam(fence.Name),
			ForeignID:   textParam(fence.ForeignId),
			Payload:     payload,
			WorkspaceID: workspace,
		})
		return row.Payload, writeErr
	})
	if err != nil {
		return gen.Fence{}, geometryWriteError(workspace, err)
	}
	item, err := decodePayload[gen.Fence](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertFence(item, payloadSignature(row.Payload))
		}
		s.emitMetadataChange(MetadataChange{
			ID:        item.Id.String(),
			Type:      metadataTypeFence,
			Operation: metadataOperationCreate,
			Timestamp: s.now().UTC(),
		})
	}
	return item, err
}

// GetFence returns a fence visible to the caller's workspace, if bound.
func (s *Service) GetFence(ctx context.Context, id openapi_types.UUID) (gen.Fence, error) {
	var row sqlcgen.Fence
	var err error
	if workspace := geometryWorkspaceID(ctx); workspace.Valid {
		row, err = s.queries.GetWorkspaceFence(ctx, sqlcgen.GetWorkspaceFenceParams{WorkspaceID: workspace, ID: uuidParam(id)})
	} else if cache := s.metadataCache(); cache != nil {
		if item, ok := cache.FenceByID(id.String()); ok {
			return item, nil
		}
		return gen.Fence{}, notFound("fence not found")
	} else {
		row, err = s.queries.GetFence(ctx, uuidParam(id))
	}
	if err != nil {
		return gen.Fence{}, translateDBError(err)
	}
	return decodePayload[gen.Fence](row.Payload)
}

// UpdateFence replaces a fence document visible to the caller's workspace, if bound.
func (s *Service) UpdateFence(ctx context.Context, id openapi_types.UUID, body json.RawMessage) (gen.Fence, error) {
	fence, payload, err := normalizeFence(body, uuid.UUID(id))
	if err != nil {
		return gen.Fence{}, err
	}
	var row sqlcgen.Fence
	workspace := geometryWorkspaceID(ctx)
	expected := expectedGeometryForeignID(ctx)
	if expected.Valid && (fence.ForeignId == nil || *fence.ForeignId != expected.String) {
		return gen.Fence{}, badRequest("body foreign_id must match the expected foreign ID")
	}
	operator := geometryScope(ctx).IsOperator()
	if operator {
		workspace, err = s.queries.GetFenceWorkspace(ctx, uuidParam(id))
		if err != nil {
			return gen.Fence{}, translateDBError(err)
		}
	}
	if workspace.Valid || operator {
		payload, err = s.canonicalWorkspaceFenceZone(ctx, workspace, fence, payload)
		if err != nil {
			return gen.Fence{}, err
		}
	}
	err = s.writeGeometryWithReceipt(ctx, metadataTypeFence, id, false, func(queries sqlcgen.Querier) ([]byte, error) {
		var writeErr error
		if workspace.Valid || operator {
			row, writeErr = queries.UpdateFenceWithOwner(ctx, sqlcgen.UpdateFenceWithOwnerParams{
				WorkspaceID: workspace, ID: uuidParam(id), Name: textParam(fence.Name), ForeignID: textParam(fence.ForeignId), Payload: payload,
				ExpectedForeignID: expected,
			})
		} else {
			row, writeErr = queries.UpdateFence(ctx, sqlcgen.UpdateFenceParams{
				ID: uuidParam(id), Name: textParam(fence.Name), ForeignID: textParam(fence.ForeignId), Payload: payload,
			})
		}
		return row.Payload, writeErr
	})
	if err != nil {
		return gen.Fence{}, geometryWriteError(workspace, err)
	}
	item, err := decodePayload[gen.Fence](row.Payload)
	if err == nil {
		if cache := s.metadataCache(); cache != nil {
			cache.UpsertFence(item, payloadSignature(row.Payload))
		}
		s.emitMetadataChange(MetadataChange{
			ID:        item.Id.String(),
			Type:      metadataTypeFence,
			Operation: metadataOperationUpdate,
			Timestamp: s.now().UTC(),
		})
	}
	return item, err
}

// DeleteFence removes a fence visible to the caller's workspace, if bound.
func (s *Service) DeleteFence(ctx context.Context, id openapi_types.UUID) error {
	var owner pgtype.Text
	workspace := geometryWorkspaceID(ctx)
	err := s.writeGeometryWithReceipt(ctx, metadataTypeFence, id, true, func(queries sqlcgen.Querier) ([]byte, error) {
		var writeErr error
		if workspace.Valid {
			owner, writeErr = queries.DeleteWorkspaceFence(ctx, sqlcgen.DeleteWorkspaceFenceParams{
				WorkspaceID: workspace, ID: uuidParam(id), ExpectedForeignID: expectedGeometryForeignID(ctx),
			})
		} else {
			owner, writeErr = queries.DeleteFence(ctx, uuidParam(id))
		}
		return nil, writeErr
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return notFound("fence not found")
	}
	if err != nil {
		return translateDBError(err)
	}
	if cache := s.metadataCache(); cache != nil {
		cache.DeleteFence(id)
	}
	s.clearFenceRuntime(id.String())
	s.emitMetadataDelete(metadataTypeFence, id.String(), owner)
	return nil
}

// ListFenceLocations returns active latest locations currently inside a fence.
func (s *Service) ListFenceLocations(ctx context.Context, id openapi_types.UUID) ([]gen.Location, error) {
	return s.ListFenceLocationsQuery(ctx, id, false)
}

// ListFenceProviders returns providers with active latest locations inside a fence.
func (s *Service) ListFenceProviders(ctx context.Context, id openapi_types.UUID) ([]gen.LocationProvider, error) {
	return s.ListFenceProvidersQuery(ctx, id, false)
}

// ProcessLocations checks a bound caller's provider scope across the batch
// before validating, storing, and republishing provider location updates.
func (s *Service) ProcessLocations(ctx context.Context, locations []gen.Location) error {
	if s.UsesDurableIngress() && len(locations) > maxObservationBatch {
		return badRequest("observation batches may contain at most 1024 items")
	}
	if providerID := boundIngressProvider(ctx); providerID != "" {
		for _, location := range locations {
			if location.ProviderId != providerID {
				return ingressProviderForbidden()
			}
		}
	}
	if err := s.validateExplicitTracks(ctx, locations); err != nil {
		return err
	}
	if err := s.validateWorkspaceObservationSources(ctx, locations); err != nil {
		return err
	}
	if s.cfg.AppendObservations != nil {
		return s.appendLocations(ctx, locations)
	}
	for _, input := range locations {
		location := s.applyLocationDefaults(ctx, input)
		if locationCRS(location) == "local" {
			if _, err := s.zoneForLocationSource(ctx, location); err != nil {
				return err
			}
		}
		resolvedLocation, err := s.resolveLocationTrackables(ctx, location)
		if err != nil {
			return err
		}
		itemCtx := observability.WithIngestTransport(ctx, observability.IngestTransportFromContext(ctx))
		itemCtx, span := s.telemetry().StartSpan(itemCtx, "hub.ingest.location",
			attribute.String("provider_id", resolvedLocation.ProviderId),
			attribute.String("provider_type", resolvedLocation.ProviderType),
			attribute.String("source", resolvedLocation.Source),
			attribute.StringSlice("trackable_ids", stringSliceValue(resolvedLocation.Trackables)),
		)
		start := time.Now()
		if err := validateLocation(resolvedLocation); err != nil {
			span.RecordError(err)
			s.telemetry().RecordIngestRecord(itemCtx, "location", "invalid")
			span.End()
			return err
		}
		if err := s.recordLocation(itemCtx, resolvedLocation, s.cfg.LocationTTL); err != nil {
			span.RecordError(err)
			s.telemetry().RecordIngestRecord(itemCtx, "location", "failed")
			span.End()
			return err
		}
		s.telemetry().RecordProcessingDuration(itemCtx, "location_ingest", "location", time.Since(start))
		span.End()
	}
	return nil
}

func (s *Service) resolveLocationTrackables(ctx context.Context, location gen.Location) (gen.Location, error) {
	if location.Trackables != nil && len(*location.Trackables) > 0 {
		return location, nil
	}
	providerID := strings.TrimSpace(location.ProviderId)
	if providerID == "" {
		return location, nil
	}

	var matches []gen.Trackable
	if cache := s.metadataCache(); cache != nil {
		matches = cache.TrackablesByProviderID(providerID)
	} else {
		trackables, err := s.ListTrackables(ctx)
		if err != nil {
			return gen.Location{}, err
		}
		matches = trackablesForProvider(trackables, providerID)
	}
	if len(matches) == 0 {
		return location, nil
	}

	out, err := cloneLocation(location)
	if err != nil {
		return gen.Location{}, err
	}
	trackableIDs := make(gen.StringIdList, 0, len(matches))
	for _, trackable := range matches {
		trackableIDs = append(trackableIDs, trackable.Id.String())
	}
	out.Trackables = &trackableIDs
	associated := true
	out.Associated = &associated
	return out, nil
}

func trackablesForProvider(trackables []gen.Trackable, providerID string) []gen.Trackable {
	matches := make([]gen.Trackable, 0, 1)
	for _, trackable := range trackables {
		for _, candidate := range stringSliceValue(trackable.LocationProviders) {
			if candidate == providerID {
				matches = append(matches, trackable)
				break
			}
		}
	}
	return matches
}

// ProcessProximities checks a bound caller's provider scope across the batch
// before validating, resolving, and republishing provider proximity updates.
func (s *Service) ProcessProximities(ctx context.Context, proximities []gen.Proximity) error {
	if s.UsesDurableIngress() && len(proximities) > maxObservationBatch {
		return badRequest("observation batches may contain at most 1024 items")
	}
	if providerID := boundIngressProvider(ctx); providerID != "" {
		for _, proximity := range proximities {
			if proximity.ProviderId != providerID {
				return ingressProviderForbidden()
			}
		}
		if len(proximities) != 0 {
			return badRequest("workspace providers require an explicit trackable and cannot accept proximity observations")
		}
	}
	if len(s.cfg.ExplicitTrackableProviders) != 0 {
		for _, proximity := range proximities {
			if s.cfg.ExplicitTrackableProviders.Requires(proximity.ProviderId) {
				return badRequest("provider requires an explicit trackable and cannot accept proximity observations")
			}
		}
	}
	if s.cfg.AppendObservations != nil {
		return s.appendProximities(ctx, proximities)
	}
	for _, input := range proximities {
		proximity := input
		if proximity.TimestampGenerated == nil {
			now := s.now().UTC()
			proximity.TimestampGenerated = &now
		}
		itemCtx := observability.WithIngestTransport(ctx, observability.IngestTransportFromContext(ctx))
		itemCtx, span := s.telemetry().StartSpan(itemCtx, "hub.ingest.proximity",
			attribute.String("provider_id", proximity.ProviderId),
			attribute.String("provider_type", proximity.ProviderType),
			attribute.String("source", proximity.Source),
		)
		start := time.Now()
		if strings.TrimSpace(proximity.ProviderId) == "" || !validTechnology(proximity.ProviderType) || strings.TrimSpace(proximity.Source) == "" {
			err := badRequest("proximity entries require provider_id, provider_type, and source")
			span.RecordError(err)
			s.telemetry().RecordIngestRecord(itemCtx, "proximity", "invalid")
			span.End()
			return err
		}
		if err := s.publishProximity(proximity); err != nil {
			span.RecordError(err)
			s.telemetry().RecordIngestRecord(itemCtx, "proximity", "failed")
			span.End()
			return err
		}
		location, err := s.locationFromProximity(itemCtx, proximity)
		if err != nil {
			span.RecordError(err)
			s.telemetry().RecordIngestRecord(itemCtx, "proximity", "failed")
			span.End()
			return err
		}
		location, err = s.resolveLocationTrackables(itemCtx, location)
		if err != nil {
			span.End()
			return err
		}
		if err := s.recordLocation(itemCtx, location, s.cfg.ProximityTTL); err != nil {
			span.RecordError(err)
			s.telemetry().RecordIngestRecord(itemCtx, "proximity", "failed")
			span.End()
			return err
		}
		s.telemetry().RecordProcessingDuration(itemCtx, "proximity_ingest", "proximity", time.Since(start))
		span.End()
	}
	return nil
}

func (s *Service) publishProximity(proximity gen.Proximity) error {
	if s.bus == nil {
		return nil
	}
	event, err := newEvent(EventProximity, ScopeRaw, proximityTime(proximity), proximity.ProviderId, "", "", s.cfg.HubID, ProximityEnvelope{Proximity: proximity})
	if err != nil {
		return err
	}
	s.bus.Emit(event)
	return nil
}

func (s *Service) locationFromProximity(ctx context.Context, proximity gen.Proximity) (_ gen.Location, err error) {
	start := time.Now()
	outcome := "no_change"
	defer func() {
		s.telemetry().RecordMachineEvaluation(ctx, "proximity_hysteresis", "observation", "live", outcome, time.Since(start), err)
	}()
	zone, err := s.zoneForLocationSource(ctx, gen.Location{Source: proximity.Source})
	if err != nil {
		return gen.Location{}, err
	}
	now := s.now()
	policyDefaults := s.defaultProximityResolutionPolicy()
	candidate, err := resolveProximityCandidate(proximity, []gen.Zone{zone}, policyDefaults)
	if err != nil {
		return gen.Location{}, err
	}
	stateKey := proximityResolutionStateKey(proximity.ProviderType, proximity.ProviderId)
	state, err := s.loadProximityState(ctx, stateKey)
	if err != nil {
		return gen.Location{}, err
	}
	currentZone, err := s.proximityStateZone(ctx, state.ResolvedZoneID)
	if err != nil {
		return gen.Location{}, err
	}
	resolution, clearState, err := resolveProximity(proximity, candidate, currentZone, state, policyDefaults, now)
	if err != nil {
		return gen.Location{}, err
	}
	if clearState {
		if state.ResolvedZoneID != "" {
			outcome = "exit"
		}
		s.processingState().DeleteProximityState(stateKey)
	} else if err := s.storeProximityState(ctx, stateKey, resolution.State, resolution.Policy.StaleStateTTL); err != nil {
		return gen.Location{}, err
	} else if state.ResolvedZoneID != resolution.State.ResolvedZoneID {
		outcome = "zone_change"
	}
	s.telemetry().RecordProcessingDuration(ctx, "proximity_resolution", "proximity", time.Since(start))
	return deriveLocationFromProximity(proximity, resolution.Zone, resolution.Sticky), nil
}

func (s *Service) defaultProximityResolutionPolicy() proximityResolutionPolicy {
	positionMode := strings.TrimSpace(s.cfg.ProximityResolutionPositionMode)
	if positionMode == "" {
		positionMode = "zone_position"
	}
	return proximityResolutionPolicy{
		EntryConfidenceMin: s.cfg.ProximityResolutionEntryConfidenceMin,
		ExitGraceDuration:  s.cfg.ProximityResolutionExitGraceDuration,
		BoundaryGrace:      s.cfg.ProximityResolutionBoundaryGrace,
		MinDwellDuration:   s.cfg.ProximityResolutionMinDwellDuration,
		PositionMode:       positionMode,
		FallbackRadius:     s.cfg.ProximityResolutionFallbackRadius,
		StaleStateTTL:      s.cfg.ProximityResolutionStaleStateTTL,
	}
}

func (s *Service) loadProximityState(ctx context.Context, key string) (proximityResolutionState, error) {
	_ = ctx
	state, ok := s.processingState().GetProximityState(key)
	if !ok {
		return proximityResolutionState{}, nil
	}
	return state, nil
}

func (s *Service) storeProximityState(ctx context.Context, key string, state proximityResolutionState, ttl time.Duration) error {
	_ = ctx
	s.processingState().SetProximityState(key, state, ttl)
	return nil
}

func (s *Service) proximityStateZone(ctx context.Context, id string) (*gen.Zone, error) {
	zoneID, err := uuid.Parse(id)
	if err != nil {
		return nil, nil
	}
	zone, err := s.GetZone(ctx, zoneID)
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &zone, nil
}

func resolveProximityCandidate(proximity gen.Proximity, zones []gen.Zone, defaults proximityResolutionPolicy) (resolvedProximity, error) {
	for _, zone := range zones {
		if zone.Id.String() != proximity.Source && (zone.ForeignId == nil || *zone.ForeignId != proximity.Source) {
			continue
		}
		if !isProximityZoneType(zone.Type) {
			return resolvedProximity{}, badRequest("proximity source zone must be an rfid or ibeacon zone")
		}
		if zone.Position == nil {
			return resolvedProximity{}, badRequest("proximity source zone does not expose a position")
		}
		policy, err := proximityPolicyForZone(zone, defaults)
		if err != nil {
			return resolvedProximity{}, err
		}
		return resolvedProximity{Zone: zone, Policy: policy}, nil
	}
	return resolvedProximity{}, badRequest("proximity source did not match a known zone id or foreign_id")
}

func resolveProximity(proximity gen.Proximity, candidate resolvedProximity, currentZone *gen.Zone, state proximityResolutionState, defaults proximityResolutionPolicy, now time.Time) (resolvedProximity, bool, error) {
	if candidate.Policy.EntryConfidenceMin > 0 {
		confidence, ok := proximityConfidence(proximity.Properties)
		if !ok || confidence < candidate.Policy.EntryConfidenceMin {
			return resolvedProximity{}, false, badRequest("proximity confidence below configured minimum")
		}
	}
	if currentZone == nil || strings.TrimSpace(state.ResolvedZoneID) == "" {
		return enterResolvedZone(candidate, proximity, now), false, nil
	}
	current, err := resolvedZoneFromCurrent(*currentZone, defaults)
	if err != nil {
		return resolvedProximity{}, false, err
	}
	if proximityStateExpired(state, current.Policy, now) {
		return enterResolvedZone(candidate, proximity, now), false, nil
	}
	current.State = state
	current.State.LastCandidateID = candidate.Zone.Id.String()
	current.State.LastCandidateAt = now
	current.State.ResolutionMethod = "proximity_zone"
	if current.Zone.Id == candidate.Zone.Id {
		current.State.LastConfirmedAt = now
		current.State.LastEmittedAt = now
		return current, false, nil
	}
	if now.Sub(state.EnteredAt) < current.Policy.MinDwellDuration {
		current.Sticky = true
		current.State.LastEmittedAt = now
		return current, false, nil
	}
	if current.Policy.ExitGraceDuration > 0 && zonesWithinBoundaryGrace(current.Zone, current.Policy, candidate.Zone, candidate.Policy) && now.Sub(state.LastConfirmedAt) <= current.Policy.ExitGraceDuration {
		current.Sticky = true
		current.State.LastEmittedAt = now
		return current, false, nil
	}
	return enterResolvedZone(candidate, proximity, now), false, nil
}

func enterResolvedZone(candidate resolvedProximity, proximity gen.Proximity, now time.Time) resolvedProximity {
	state := proximityResolutionState{
		ResolvedZoneID:   candidate.Zone.Id.String(),
		EnteredAt:        now,
		LastConfirmedAt:  now,
		LastEmittedAt:    now,
		LastCandidateID:  proximity.Source,
		LastCandidateAt:  now,
		ResolutionMethod: "proximity_zone",
	}
	candidate.State = state
	candidate.Sticky = false
	return candidate
}

func resolvedZoneFromCurrent(zone gen.Zone, defaults proximityResolutionPolicy) (resolvedProximity, error) {
	if zone.Position == nil {
		return resolvedProximity{}, badRequest("resolved proximity zone no longer exposes a position")
	}
	policy, err := proximityPolicyForZone(zone, defaults)
	if err != nil {
		return resolvedProximity{}, err
	}
	return resolvedProximity{Zone: zone, Policy: policy}, nil
}

func deriveLocationFromProximity(proximity gen.Proximity, zone gen.Zone, sticky bool) gen.Location {
	crs := "EPSG:4326"
	properties := mergeProximityResolutionProperties(proximity.Properties, zone.Id.String(), sticky)
	return gen.Location{
		Accuracy:           proximity.Accuracy,
		Floor:              zone.Floor,
		Crs:                &crs,
		Position:           *zone.Position,
		Properties:         properties,
		ProviderId:         proximity.ProviderId,
		ProviderType:       proximity.ProviderType,
		Source:             zone.Id.String(),
		TimestampGenerated: proximity.TimestampGenerated,
		TimestampSent:      proximity.TimestampSent,
	}
}

func (s *Service) recordLocation(ctx context.Context, location gen.Location, ttl time.Duration) error {
	start := time.Now()
	if !s.processingState().Deduplicate(dedupLocationKey(location), s.cfg.DedupTTL) {
		s.telemetry().RecordIngestRecord(ctx, "location", "deduplicated")
		return nil
	}
	s.telemetry().RecordIngestRecord(ctx, "location", "accepted")
	if !s.processingState().SetLatestLocation(latestLocationKey(location.ProviderId, location.Source), location, ttl) {
		return s.processAssociatedTrackableCandidates(ctx, location)
	}
	if s.nativeQueue != nil {
		s.nativeQueue.Submit(derivedLocationWork{Context: ctx, Location: location, EnqueuedAt: time.Now()})
		s.telemetry().RecordProcessingDuration(ctx, "location_record", "location", time.Since(start))
		return nil
	}
	return s.processNativeLocation(ctx, location)
}

func (s *Service) processNativeLocation(ctx context.Context, location gen.Location) error {
	stageCtx, span := s.telemetry().StartSpan(ctx, "hub.process.native_location",
		attribute.String("provider_id", location.ProviderId),
		attribute.String("source", location.Source),
	)
	start := time.Now()
	if err := s.publishNativeLocation(stageCtx, location); err != nil {
		span.RecordError(err)
		span.End()
		return err
	}
	if s.derivedQueue != nil {
		s.derivedQueue.Submit(derivedLocationWork{Context: stageCtx, Location: location, EnqueuedAt: time.Now()})
	} else if err := s.processDecisionLocation(stageCtx, location); err != nil {
		span.End()
		return err
	}

	s.telemetry().RecordProcessingDuration(stageCtx, "native_publication", "location", time.Since(start))
	span.End()
	return nil
}

func (s *Service) processDecisionLocation(ctx context.Context, location gen.Location) error {
	stageCtx, span := s.telemetry().StartSpan(ctx, "hub.process.decision_location",
		attribute.String("provider_id", location.ProviderId),
		attribute.String("source", location.Source),
	)
	defer span.End()
	return s.processDecisionLocationStage(stageCtx, span, location)
}

func (s *Service) processDecisionLocationBatch(ctx context.Context, batch []derivedLocationWork) error {
	var batchErr error
	for _, work := range batch {
		workCtx := queuedLocationContext(ctx, work.Context)
		stageCtx, span := s.telemetry().StartSpan(workCtx, "hub.process.decision_location",
			attribute.String("provider_id", work.Location.ProviderId),
			attribute.String("source", work.Location.Source),
		)
		if err := s.processDecisionLocationStage(stageCtx, span, work.Location); err != nil && batchErr == nil {
			batchErr = err
		}
		span.End()
	}
	return batchErr
}

func (s *Service) processDecisionLocationStage(stageCtx context.Context, span oteltrace.Span, location gen.Location) error {
	start := time.Now()
	// Provider publication is independent of trackable rule selection.
	if err := s.processDerivedLocation(stageCtx, location, true); err != nil {
		span.RecordError(err)
		return err
	}
	if err := s.processAssociatedTrackableCandidates(stageCtx, location); err != nil {
		span.RecordError(err)
		return err
	}
	s.telemetry().RecordProcessingDuration(stageCtx, "decision_stage", "location", time.Since(start))
	return nil
}

func (s *Service) processAssociatedTrackableCandidates(ctx context.Context, location gen.Location) error {
	for _, id := range stringSliceValue(location.Trackables) {
		if err := s.processTrackableCandidate(ctx, id, location); err != nil {
			return err
		}
	}
	return nil
}

// processDerivedLocation publishes alternate provider projections. Trackable
// decisions run separately, after selecting a significant provider observation.
func (s *Service) processDerivedLocation(ctx context.Context, location gen.Location, emit bool) error {
	if s.bus == nil {
		return nil
	}
	view := newDerivedLocationView(s, location)
	if err := s.publishFenceObservation(ctx, location, false); err != nil {
		return err
	}
	var projected *gen.Location
	var scope EventScope
	var ok bool
	var err error
	if view.NativeScope() == ScopeLocal {
		projected, ok, err = view.WGS84(ctx)
		scope = ScopeEPSG4326
	} else {
		projected, ok, err = view.Local(ctx)
		scope = ScopeLocal
	}
	if err != nil || !ok {
		return nil
	}
	if emit {
		return s.publishLocationScope(ctx, *projected, scope)
	}
	return nil
}

func (s *Service) enqueueCollisionWork(ctx context.Context, motions []gen.TrackableMotion) error {
	if !s.cfg.CollisionsEnabled || len(motions) == 0 || trackableWorkspace(ctx).Valid {
		return nil
	}
	if s.collisionQueue == nil {
		return s.publishCollisionEvents(ctx, motions)
	}
	s.collisionQueue.Submit(collisionWork{
		Context:    ctx,
		Motions:    append([]gen.TrackableMotion(nil), motions...),
		EnqueuedAt: time.Now(),
	})
	return nil
}

func (s *Service) publishNativeLocation(ctx context.Context, location gen.Location) error {
	return s.publishLocationScope(ctx, location, nativeLocationScope(location), true)
}

func (s *Service) publishLocation(ctx context.Context, location gen.Location) error {
	if s.bus == nil {
		return nil
	}
	variants, err := s.locationVariants(ctx, location)
	if err != nil {
		return err
	}
	events := make([]Event, 0, 2)
	if variants.Local != nil {
		feature, err := locationGeoJSONFeatureCollection(*variants.Local)
		if err != nil {
			return err
		}
		event, err := newEvent(EventLocation, ScopeLocal, locationTime(*variants.Local), variants.Local.ProviderId, "", "", s.cfg.HubID, LocationEnvelope{Location: *variants.Local, GeoJSON: feature})
		if err != nil {
			return err
		}
		events = append(events, event)
	}
	if variants.WGS84 != nil {
		feature, err := locationGeoJSONFeatureCollection(*variants.WGS84)
		if err != nil {
			return err
		}
		event, err := newEvent(EventLocation, ScopeEPSG4326, locationTime(*variants.WGS84), variants.WGS84.ProviderId, "", "", s.cfg.HubID, LocationEnvelope{Location: *variants.WGS84, GeoJSON: feature})
		if err != nil {
			return err
		}
		events = append(events, event)
	}
	s.bus.EmitBatch(events)
	return nil
}

func (s *Service) publishLocationScope(_ context.Context, location gen.Location, scope EventScope, native ...bool) error {
	if s.bus == nil {
		return nil
	}
	feature, err := locationGeoJSONFeatureCollection(location)
	if err != nil {
		return err
	}
	event, err := newEvent(EventLocation, scope, locationTime(location), location.ProviderId, "", "", s.cfg.HubID, LocationEnvelope{Location: location, GeoJSON: feature})
	if err != nil {
		return err
	}
	event.Native = len(native) > 0 && native[0]
	s.bus.Emit(event)
	return nil
}

func (s *Service) buildTrackableMotionsForLocation(ctx context.Context, location gen.Location) ([]gen.TrackableMotion, error) {
	if s.bus == nil || location.Trackables == nil {
		return nil, nil
	}
	motions := make([]gen.TrackableMotion, 0, len(*location.Trackables))
	for _, id := range *location.Trackables {
		baseMotion, err := s.trackableMotionBase(ctx, id)
		if err != nil {
			return nil, err
		}
		baseMotion.Location = location
		if trackable, e := s.trackableByID(ctx, id); e == nil && trackable.Radius != nil {
			baseMotion.Geometry = circularGeometry(location, trackableRadius(trackable))
		}
		motions = append(motions, baseMotion)
	}
	return motions, nil
}

func (s *Service) publishTrackableMotionEvents(providerID string, scope EventScope, motions []gen.TrackableMotion, originals []gen.TrackableMotion) error {
	if s.bus == nil {
		return nil
	}
	events := make([]Event, 0, len(motions))
	for i, motion := range motions {
		envelope := TrackableMotionEnvelope{Motion: motion}
		if i < len(originals) {
			envelope.Original = &originals[i]
		}
		event, err := newEvent(EventTrackableMotion, scope, locationTime(motion.Location), providerID, motion.Id, "", s.cfg.HubID, envelope)
		if err != nil {
			return err
		}
		event.Native = envelope.Original != nil
		events = append(events, event)
	}
	s.bus.EmitBatch(events)
	return nil
}

func (s *Service) trackableMotionBase(ctx context.Context, id string) (gen.TrackableMotion, error) {
	baseMotion := gen.TrackableMotion{Id: id}
	if cache := s.metadataCache(); cache != nil {
		if trackable, ok := cache.TrackableByID(id); ok {
			baseMotion.Name = trackable.Name
			baseMotion.Geometry = trackable.Geometry
			baseMotion.Extrusion = trackable.Extrusion
			baseMotion.Properties = trackable.Properties
		}
		return baseMotion, nil
	}
	parsed, parseErr := uuid.Parse(id)
	if parseErr != nil {
		return baseMotion, nil
	}
	trackable, err := s.GetTrackable(ctx, openapi_types.UUID(parsed))
	if err != nil {
		return baseMotion, nil
	}
	baseMotion.Name = trackable.Name
	baseMotion.Geometry = trackable.Geometry
	baseMotion.Extrusion = trackable.Extrusion
	baseMotion.Properties = trackable.Properties
	return baseMotion, nil
}

func nativeLocationScope(location gen.Location) EventScope {
	if locationCRS(location) == "EPSG:4326" {
		return ScopeEPSG4326
	}
	return ScopeLocal
}

type locationPublicationVariants struct {
	Local *gen.Location
	WGS84 *gen.Location
}

func (s *Service) locationVariants(ctx context.Context, location gen.Location) (locationPublicationVariants, error) {
	rawCRS := locationCRS(location)
	switch {
	case rawCRS == "" || rawCRS == "local":
		localCopy, err := cloneLocation(location)
		if err != nil {
			return locationPublicationVariants{}, err
		}
		localCRS := "local"
		localCopy.Crs = &localCRS
		variants := locationPublicationVariants{Local: &localCopy}
		wgs84Location, err := s.locationToWGS84(ctx, location)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("location wgs84 transform unavailable", zap.Error(err), zap.String("provider_id", location.ProviderId), zap.String("source", location.Source))
			}
			return variants, nil
		}
		variants.WGS84 = &wgs84Location
		return variants, nil
	default:
		wgs84Location, err := s.locationToWGS84(ctx, location)
		if err != nil {
			return locationPublicationVariants{}, err
		}
		variants := locationPublicationVariants{WGS84: &wgs84Location}
		localLocation, err := s.locationToLocal(ctx, wgs84Location)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("location local transform unavailable", zap.Error(err), zap.String("provider_id", location.ProviderId), zap.String("source", location.Source), zap.String("crs", rawCRS))
			}
			return variants, nil
		}
		variants.Local = &localLocation
		return variants, nil
	}
}

func (s *Service) locationToWGS84(ctx context.Context, location gen.Location) (gen.Location, error) {
	crs := locationCRS(location)
	switch {
	case crs == "EPSG:4326":
		out, err := cloneLocation(location)
		if err != nil {
			return gen.Location{}, err
		}
		epsg := "EPSG:4326"
		out.Crs = &epsg
		return out, nil
	case crs == "" || crs == "local":
		zone, err := s.zoneForLocationSource(ctx, location)
		if err != nil {
			return gen.Location{}, err
		}
		cache := s.transformCache
		if cache == nil {
			cache = transform.NewCache()
		}
		transformer, err := cache.Get(zone)
		if err != nil {
			return gen.Location{}, err
		}
		point, err := transformer.LocalToWGS84(location.Position)
		if err != nil {
			return gen.Location{}, err
		}
		out, err := cloneLocation(location)
		if err != nil {
			return gen.Location{}, err
		}
		epsg := "EPSG:4326"
		out.Crs = &epsg
		out.Position = point
		return out, nil
	default:
		projector := s.crsTransformer
		if projector == nil {
			projector = transform.NewCRSTransformer()
		}
		point, err := projector.ToWGS84(crs, location.Position)
		if err != nil {
			return gen.Location{}, err
		}
		out, err := cloneLocation(location)
		if err != nil {
			return gen.Location{}, err
		}
		epsg := "EPSG:4326"
		out.Crs = &epsg
		out.Position = point
		return out, nil
	}
}

func (s *Service) locationToLocal(ctx context.Context, wgs84Location gen.Location) (gen.Location, error) {
	zone, err := s.zoneForLocationSource(ctx, wgs84Location)
	if err != nil {
		return gen.Location{}, err
	}
	cache := s.transformCache
	if cache == nil {
		cache = transform.NewCache()
	}
	transformer, err := cache.Get(zone)
	if err != nil {
		return gen.Location{}, err
	}
	point, err := transformer.WGS84ToLocal(wgs84Location.Position)
	if err != nil {
		return gen.Location{}, err
	}
	out, err := cloneLocation(wgs84Location)
	if err != nil {
		return gen.Location{}, err
	}
	localCRS := "local"
	out.Crs = &localCRS
	out.Position = point
	return out, nil
}

func (s *Service) zoneForLocationSource(ctx context.Context, location gen.Location) (gen.Zone, error) {
	if workspace := geometryWorkspaceID(ctx); workspace.Valid {
		id, err := s.resolveWorkspaceZoneID(ctx, workspace, location.Source)
		if errors.Is(err, pgx.ErrNoRows) {
			return gen.Zone{}, notFound("location source zone not found")
		}
		if err != nil {
			return gen.Zone{}, err
		}
		return s.GetZone(ctx, uuid.UUID(id.Bytes))
	}
	if cache := s.metadataCache(); cache != nil {
		if zone, ok := cache.ZoneBySource(location.Source); ok {
			return zone, nil
		}
		return gen.Zone{}, badRequest("location source did not match a known zone id or foreign_id")
	}
	params := sqlcgen.ResolveUnscopedZoneIDParams{Reference: textParam(&location.Source)}
	if zoneID, err := uuid.Parse(location.Source); err == nil && zoneID.String() == location.Source {
		params.ZoneID = uuidParam(zoneID)
	}
	id, err := s.queries.ResolveUnscopedZoneID(ctx, params)
	if errors.Is(err, pgx.ErrNoRows) {
		return gen.Zone{}, badRequest("location source did not match a known zone id or foreign_id")
	}
	if err != nil {
		return gen.Zone{}, err
	}
	return s.GetZone(ctx, uuid.UUID(id.Bytes))
}

func (s *Service) invalidateZoneTransform(zoneID string) {
	if s.transformCache == nil || strings.TrimSpace(zoneID) == "" {
		return
	}
	s.transformCache.Invalidate(zoneID)
}

func (s *Service) fenceCandidatesForLocation(ctx context.Context, location gen.Location) ([]gen.Fence, error) {
	if geometryWorkspaceID(ctx).Valid {
		fences, err := s.ListFences(ctx)
		if err != nil {
			return nil, err
		}
		if cache := s.metadataCache(); cache != nil && locationCRS(location) == "EPSG:4326" {
			snapshot := cache.current()
			for i, fence := range fences {
				if projected, ok := snapshot.worldFencesByID[fence.Id.String()]; ok {
					fences[i] = projected
				}
			}
		}
		return fences, nil
	}
	if cache := s.metadataCache(); cache != nil {
		radius := 0.0
		for _, id := range stringSliceValue(location.Trackables) {
			if trackable, ok := cache.TrackableByID(id); ok {
				radius = math.Max(radius, trackableRadius(trackable))
			}
		}
		snapshot := cache.current()
		if locationCRS(location) == "EPSG:4326" && snapshot.worldFenceIndexes != nil {
			snapshot.fenceIndexes = snapshot.worldFenceIndexes
		}
		return snapshot.fenceCandidatesWithRadius(location, radius)
	}
	return s.ListFences(ctx)
}

func (s *Service) providerByID(ctx context.Context, id string) (gen.LocationProvider, bool) {
	if cache := s.metadataCache(); cache != nil {
		return cache.ProviderByID(id)
	}
	provider, err := s.GetProvider(ctx, strings.TrimSpace(id))
	if err != nil {
		return gen.LocationProvider{}, false
	}
	return provider, true
}

func resolveFenceExitPolicy(fence gen.Fence, trackable gen.Trackable, hasTrackable bool, provider gen.LocationProvider, hasProvider bool) fenceExitPolicy {
	policy := fenceExitPolicy{FenceTimeout: -1, ToleranceTimeoutActive: true}
	if duration, ok, infinite := decodePositiveOrMinusOneDuration(fence.Timeout); ok {
		if infinite {
			policy.FenceTimeout = -1
		} else {
			policy.FenceTimeout = duration
		}
	}
	applyFencePolicyOverride(&policy, fence.ExitTolerance, fence.ToleranceTimeout, fence.ExitDelay)
	if hasTrackable {
		applyFencePolicyOverride(&policy, trackable.ExitTolerance, trackable.ToleranceTimeout, trackable.ExitDelay)
	}
	if hasProvider {
		applyFencePolicyOverride(&policy, provider.ExitTolerance, provider.ToleranceTimeout, provider.ExitDelay)
	}
	// Section 8.2.1.4: a tolerance region with an unset/zero tolerance
	// timeout inherits the fence timeout. An explicit -1 stays infinite.
	if policy.ExitTolerance > 0 && policy.ToleranceTimeout == 0 {
		policy.ToleranceTimeout = policy.FenceTimeout
		policy.ToleranceTimeoutActive = policy.FenceTimeout >= 0
	}
	return policy
}

func applyFencePolicyOverride(policy *fenceExitPolicy, exitTolerance *gen.PositiveNumber, toleranceTimeout *gen.PositiveOrMinusOne, exitDelay *gen.PositiveOrMinusOne) {
	if exitTolerance != nil && *exitTolerance >= 0 {
		policy.ExitTolerance = float64(*exitTolerance)
	}
	if timeout, ok, disabled := decodePositiveOrMinusOneDuration(toleranceTimeout); ok {
		if disabled {
			policy.ToleranceTimeout = -1
			policy.ToleranceTimeoutActive = false
		} else {
			policy.ToleranceTimeout = timeout
			policy.ToleranceTimeoutActive = true
		}
	}
	if delay, ok, disabled := decodePositiveOrMinusOneDuration(exitDelay); ok {
		if disabled {
			policy.ExitDelay = -1
		} else {
			policy.ExitDelay = delay
		}
	}
}

func decodePositiveOrMinusOneDuration(value *gen.PositiveOrMinusOne) (time.Duration, bool, bool) {
	if value == nil {
		return 0, false, false
	}
	if disabled, err := value.AsPositiveOrMinusOne0(); err == nil && disabled == gen.Minus1 {
		return 0, true, true
	}
	positive, err := value.AsPositiveNumber()
	if err != nil || positive < 0 {
		return 0, false, false
	}
	milliseconds := float64(positive)
	if math.IsNaN(milliseconds) || math.IsInf(milliseconds, 0) {
		return 0, false, false
	}
	if milliseconds >= float64(math.MaxInt64)/float64(time.Millisecond) {
		return time.Duration(math.MaxInt64), true, false
	}
	return time.Duration(milliseconds * float64(time.Millisecond)), true, false
}

func (s *Service) fenceByID(ctx context.Context, fenceID string) (gen.Fence, bool) {
	if cache := s.metadataCache(); cache != nil {
		fence, ok := cache.FenceByID(fenceID)
		return fence, ok
	}
	parsed, err := uuid.Parse(fenceID)
	if err != nil {
		return gen.Fence{}, false
	}
	fence, err := s.GetFence(ctx, openapi_types.UUID(parsed))
	if err != nil {
		return gen.Fence{}, false
	}
	return fence, true
}

func (s *Service) publishFenceEvent(_ context.Context, fence gen.Fence, event gen.FenceEvent) error {
	geo, err := fenceGeoJSONFeatureCollection(fence, event)
	if err != nil {
		return err
	}
	envelope := FenceEventEnvelope{Event: event, Fence: fence, GeoJSON: geo}
	busEvent, err := newEvent(EventFenceEvent, ScopeDerived, fenceEventTime(event), stringPtrValue(event.ProviderId), stringPtrValue(event.TrackableId), event.FenceId.String(), s.cfg.HubID, envelope)
	if err != nil {
		return err
	}
	s.bus.Emit(busEvent)
	return nil
}

func (s *Service) trackableByID(ctx context.Context, id string) (gen.Trackable, error) {
	if cache := s.metadataCache(); cache != nil {
		if trackable, ok := cache.TrackableByID(id); ok {
			return trackable, nil
		}
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return gen.Trackable{}, err
	}
	return s.GetTrackable(ctx, openapi_types.UUID(parsed))
}

type activeCollisionState struct {
	timers         exitTimers
	leftMotion     gen.TrackableMotion
	rightMotion    gen.TrackableMotion
	leftTrackable  gen.Trackable
	rightTrackable gen.Trackable
	distance       float64
	Active         bool      `json:"active"`
	StartTime      time.Time `json:"start_time"`
	LastSeen       time.Time `json:"last_seen"`
	LastEmitted    time.Time `json:"last_emitted"`
}

// CollisionEventForPair builds an OMLOX event with the triggering asset first.
func CollisionEventForPair(id uuid.UUID, kind gen.CollisionEventCollisionType, at, start time.Time, leftMotion gen.TrackableMotion, leftTrackable gen.Trackable, rightMotion gen.TrackableMotion, rightTrackable gen.Trackable, area *gen.CollisionEvent_CollisionArea, distance float64) gen.CollisionEvent {
	event := gen.CollisionEvent{
		Id:            id,
		CollisionType: kind,
		CollisionTime: &at,
		Collisions: []gen.Collision{
			collisionFromMotion(leftMotion, leftTrackable),
			collisionFromMotion(rightMotion, rightTrackable),
		},
		CenterDistance: &distance,
	}
	if !start.IsZero() {
		event.StartTime = &start
	}
	if area != nil {
		event.CollisionArea = area
	}
	if kind == gen.CollisionEnd {
		event.EndTime = &at
	}
	return event
}

func collisionFromMotion(motion gen.TrackableMotion, trackable gen.Trackable) gen.Collision {
	id := uuid.Nil
	if parsed, err := uuid.Parse(motion.Id); err == nil {
		id = parsed
	}
	geometry := motion.Geometry
	if geometry == nil {
		geometry = trackable.Geometry
	}
	if geometry == nil {
		geometry = circularGeometry(motion.Location, trackableRadius(trackable))
	}
	return gen.Collision{
		Id:         openapi_types.UUID(id),
		ObjectType: gen.CollisionObjectTypeTrackable,
		Position:   motion.Location.Position,
		Geometry:   *geometry,
		Floor:      motion.Location.Floor,
	}
}

func motionsCollide(leftMotion gen.TrackableMotion, leftTrackable gen.Trackable, rightMotion gen.TrackableMotion, rightTrackable gen.Trackable, leftPoint, rightPoint [2]float64, defaultRadiusMeters float64) (bool, *gen.CollisionEvent_CollisionArea, float64) {
	distanceSquared := collisionDistanceSquaredMeters(leftMotion.Location, rightMotion.Location, leftPoint, rightPoint)
	distanceMeters := math.Sqrt(distanceSquared)
	distance := float64(distanceMeters)
	radius := effectiveRadiusMeters(leftTrackable, defaultRadiusMeters) + effectiveRadiusMeters(rightTrackable, defaultRadiusMeters)
	if distanceSquared <= radius*radius && locationHeightGap(leftMotion.Location, leftTrackable.Extrusion, rightMotion.Location, rightTrackable.Extrusion) == 0 {
		area := circularIntersection(leftMotion.Location, rightMotion.Location, trackableRadius(leftTrackable), trackableRadius(rightTrackable))
		return true, area, distance
	}
	return false, nil, distance
}

func motionsMayCollide(leftMotion gen.TrackableMotion, leftPoint [2]float64, leftTrackable gen.Trackable, rightMotion gen.TrackableMotion, rightPoint [2]float64, rightTrackable gen.Trackable, defaultRadiusMeters float64) bool {
	maxDistanceMeters := effectiveRadiusMeters(leftTrackable, defaultRadiusMeters) + effectiveRadiusMeters(rightTrackable, defaultRadiusMeters)
	dxMeters, dyMeters := collisionAxisDistancesMeters(leftMotion.Location, rightMotion.Location, leftPoint, rightPoint)
	return dxMeters <= maxDistanceMeters && dyMeters <= maxDistanceMeters
}

func collisionPairKey(leftID, rightID string) string {
	ids := []string{leftID, rightID}
	sort.Strings(ids)
	return fmt.Sprintf("hub:collision:%s:%s", ids[0], ids[1])
}

func stringPtrValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func timeValue(v *time.Time) time.Time {
	if v == nil {
		return time.Time{}
	}
	return *v
}

func locationTime(location gen.Location) time.Time {
	if location.TimestampGenerated != nil {
		return *location.TimestampGenerated
	}
	if location.TimestampSent != nil {
		return *location.TimestampSent
	}
	return time.Time{}
}

func proximityTime(proximity gen.Proximity) time.Time {
	if proximity.TimestampGenerated != nil {
		return *proximity.TimestampGenerated
	}
	if proximity.TimestampSent != nil {
		return *proximity.TimestampSent
	}
	return time.Time{}
}

func fenceEventTime(event gen.FenceEvent) time.Time {
	if event.ExitTime != nil {
		return *event.ExitTime
	}
	if event.EntryTime != nil {
		return *event.EntryTime
	}
	return time.Time{}
}

func locationGeoJSONFeatureCollection(location gen.Location) (GeoJSONFeatureCollection, error) {
	return GeoJSONFeatureCollection{
		Type: "FeatureCollection",
		Features: []GeoJSONFeature{{
			Type:       "Feature",
			Geometry:   location.Position,
			Properties: locationProperties(location),
		}},
	}, nil
}

func fenceGeoJSONFeatureCollection(fence gen.Fence, event gen.FenceEvent) (GeoJSONFeatureCollection, error) {
	region, err := fenceRegionGeometry(fence.Region)
	if err != nil {
		return GeoJSONFeatureCollection{}, err
	}
	return GeoJSONFeatureCollection{
		Type: "FeatureCollection",
		Features: []GeoJSONFeature{{
			Type:       "Feature",
			Geometry:   region,
			Properties: fenceGeoJSONProperties(fence, event),
		}},
	}, nil
}

func locationProperties(location gen.Location) map[string]any {
	properties := make(map[string]any, 15)
	setProperty(properties, "accuracy", location.Accuracy)
	setProperty(properties, "associated", location.Associated)
	setProperty(properties, "course", location.Course)
	setProperty(properties, "crs", location.Crs)
	setProperty(properties, "elevation_ref", location.ElevationRef)
	setProperty(properties, "floor", location.Floor)
	setProperty(properties, "heading_accuracy", location.HeadingAccuracy)
	setProperty(properties, "magnetic_heading", location.MagneticHeading)
	if location.Properties != nil {
		properties["properties"] = cloneExtensionProperties(*location.Properties)
	}
	properties["provider_id"] = location.ProviderId
	properties["provider_type"] = location.ProviderType
	properties["source"] = location.Source
	setProperty(properties, "speed", location.Speed)
	setProperty(properties, "timestamp_generated", location.TimestampGenerated)
	setProperty(properties, "timestamp_sent", location.TimestampSent)
	if location.Trackables != nil {
		properties["trackables"] = append([]string(nil), []string(*location.Trackables)...)
	}
	setProperty(properties, "true_heading", location.TrueHeading)
	return properties
}

func fenceEventProperties(event gen.FenceEvent) map[string]any {
	properties := make(map[string]any, 9)
	setProperty(properties, "entry_time", event.EntryTime)
	properties["event_type"] = event.EventType
	setProperty(properties, "exit_time", event.ExitTime)
	properties["fence_id"] = event.FenceId
	setProperty(properties, "foreign_id", event.ForeignId)
	properties["id"] = event.Id
	if event.Properties != nil {
		properties["properties"] = cloneExtensionProperties(*event.Properties)
	}
	setProperty(properties, "provider_id", event.ProviderId)
	setProperty(properties, "trackable_id", event.TrackableId)
	if event.Trackables != nil {
		properties["trackables"] = append([]string(nil), []string(*event.Trackables)...)
	}
	return properties
}

func setProperty[T any](properties map[string]any, key string, value *T) {
	if value != nil {
		properties[key] = *value
	}
}

func cloneExtensionProperties(properties gen.ExtensionProperties) map[string]any {
	cloned := make(map[string]any, len(properties))
	for key, value := range properties {
		cloned[key] = value
	}
	return cloned
}

func fenceRegionGeometry(region gen.Fence_Region) (any, error) {
	if point, err := region.AsPoint(); err == nil {
		return point, nil
	}
	if polygon, err := region.AsPolygon(); err == nil {
		return polygon, nil
	}
	return nil, badRequest("unsupported fence region geometry")
}

func collisionAreaPoint(point [2]float64) gen.CollisionEvent_CollisionArea {
	area := gen.CollisionEvent_CollisionArea{}
	geo := gen.Point{Type: "Point"}
	_ = geo.Coordinates.FromGeoJsonPosition2D([]float64{float64(point[0]), float64(point[1])})
	_ = area.FromPoint(geo)
	return area
}

const defaultCollisionRadiusMeters = 0.5

func effectiveRadiusMeters(trackable gen.Trackable, _ float64) float64 {
	return trackableRadius(trackable)
}

func pointSquarePolygon(location gen.Location, radiusMeters float64) *gen.Polygon {
	point, err := point2D(location.Position)
	if err != nil {
		return nil
	}
	return squarePolygon(point, locationCRS(location), radiusMeters)
}

func squarePolygon(center [2]float64, crs string, radiusMeters float64) *gen.Polygon {
	dx, dy := collisionMetersToCoordinateOffsets(crs, center, radiusMeters)
	polygon := gen.Polygon{Type: "Polygon"}
	ring := []gen.GeoJsonPosition{}
	points := [][2]float64{
		{center[0] - dx, center[1] - dy},
		{center[0] + dx, center[1] - dy},
		{center[0] + dx, center[1] + dy},
		{center[0] - dx, center[1] + dy},
		{center[0] - dx, center[1] - dy},
	}
	for _, p := range points {
		pos := gen.GeoJsonPosition{}
		_ = pos.FromGeoJsonPosition2D([]float64{float64(p[0]), float64(p[1])})
		ring = append(ring, pos)
	}
	polygon.Coordinates = [][]gen.GeoJsonPosition{ring}
	return &polygon
}

func collisionDistanceSquaredMeters(leftLocation, rightLocation gen.Location, leftPoint, rightPoint [2]float64) float64 {
	dx, dy := collisionAxisDistancesMeters(leftLocation, rightLocation, leftPoint, rightPoint)
	return dx*dx + dy*dy
}

func collisionAxisDistancesMeters(leftLocation, rightLocation gen.Location, leftPoint, rightPoint [2]float64) (float64, float64) {
	if collisionUsesWGS84(leftLocation, rightLocation) {
		// Tradeoff: use a cheap equirectangular-style approximation instead of
		// haversine/geodesic math so collision candidate checks stay lightweight
		// on the decision hot path. This is accurate enough for the short-range
		// thresholds the hub currently evaluates, but it is not intended for
		// long-distance navigation or great-circle measurements.
		latRad := degreesToRadians((leftPoint[1] + rightPoint[1]) / 2)
		return metersPerLongitudeDegreeAtLatitude(latRad) * math.Abs(math.Remainder(leftPoint[0]-rightPoint[0], 360)), metersPerLatitudeDegree * math.Abs(leftPoint[1]-rightPoint[1])
	}
	return math.Abs(leftPoint[0] - rightPoint[0]), math.Abs(leftPoint[1] - rightPoint[1])
}

func collisionMetersToCoordinateOffsets(crs string, center [2]float64, radiusMeters float64) (float64, float64) {
	if strings.TrimSpace(crs) == "EPSG:4326" {
		// Tradeoff: derive a square envelope from the same planar approximation
		// used for distance checks so fallback collision geometry stays fast and
		// consistent with the runtime threshold model.
		latRad := degreesToRadians(center[1])
		return radiusMeters / metersPerLongitudeDegreeAtLatitude(latRad), radiusMeters / metersPerLatitudeDegree
	}
	return radiusMeters, radiusMeters
}

func collisionUsesWGS84(leftLocation, rightLocation gen.Location) bool {
	return strings.TrimSpace(locationCRS(leftLocation)) == "EPSG:4326" && strings.TrimSpace(locationCRS(rightLocation)) == "EPSG:4326"
}

const metersPerLatitudeDegree = 111_320.0

func metersPerLongitudeDegreeAtLatitude(latitudeRadians float64) float64 {
	value := metersPerLatitudeDegree * math.Cos(latitudeRadians)
	if math.Abs(value) < math.SmallestNonzeroFloat64 {
		return math.SmallestNonzeroFloat64
	}
	return value
}

func degreesToRadians(value float64) float64 {
	return value * math.Pi / 180
}

type bounds struct {
	minX float64
	minY float64
	maxX float64
	maxY float64
}

func polygonBounds(polygon gen.Polygon) (bounds, error) {
	if len(polygon.Coordinates) == 0 {
		return bounds{}, fmt.Errorf("polygon has no coordinates")
	}
	out := bounds{minX: math.MaxFloat64, minY: math.MaxFloat64, maxX: -math.MaxFloat64, maxY: -math.MaxFloat64}
	for _, pos := range polygon.Coordinates[0] {
		xy, err := pos.AsGeoJsonPosition2D()
		if err != nil || len(xy) < 2 {
			continue
		}
		x := float64(xy[0])
		y := float64(xy[1])
		if x < out.minX {
			out.minX = x
		}
		if x > out.maxX {
			out.maxX = x
		}
		if y < out.minY {
			out.minY = y
		}
		if y > out.maxY {
			out.maxY = y
		}
	}
	if out.minX == math.MaxFloat64 {
		return bounds{}, fmt.Errorf("polygon bounds unavailable")
	}
	return out, nil
}

func normalizeZone(body json.RawMessage, forcedID uuid.UUID) (gen.Zone, []byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return gen.Zone{}, nil, badRequest("invalid zone payload")
	}
	t, _ := doc["type"].(string)
	if t != "uwb" && t != "wifi" && t != "rfid" && t != "ibeacon" {
		return gen.Zone{}, nil, badRequest("zone type must be uwb, wifi, rfid, or ibeacon")
	}
	incomplete, _ := doc["incomplete_configuration"].(bool)
	_, hasPosition := doc["position"]
	_, hasGCPs := doc["ground_control_points"]
	if incomplete && (hasPosition || hasGCPs) {
		return gen.Zone{}, nil, badRequest("incomplete zones must omit position and ground_control_points")
	}
	if !incomplete && (t == "rfid" || t == "ibeacon") {
		if doc["position"] == nil {
			return gen.Zone{}, nil, badRequest("complete proximity zones require a WGS84 position")
		}
		if hasGCPs {
			return gen.Zone{}, nil, badRequest("proximity zones must omit ground_control_points")
		}
	}
	if !incomplete && t != "rfid" && t != "ibeacon" && doc["ground_control_points"] == nil {
		return gen.Zone{}, nil, badRequest("complete zones require ground_control_points")
	}
	if err := validateZoneProperties(doc["properties"]); err != nil {
		return gen.Zone{}, nil, err
	}
	if forcedID == uuid.Nil {
		if _, ok := doc["id"]; !ok {
			doc["id"] = ids.NewString()
		}
	} else {
		doc["id"] = forcedID.String()
	}
	payload, err := json.Marshal(doc)
	if err != nil {
		return gen.Zone{}, nil, err
	}
	zone, err := decodePayload[gen.Zone](payload)
	if err != nil {
		return gen.Zone{}, nil, badRequest("invalid zone payload")
	}
	if zone.Position != nil {
		if err := validatePoint(*zone.Position, true); err != nil {
			return gen.Zone{}, nil, err
		}
	}
	if err := nonnegative("radius", zone.Radius); err != nil {
		return gen.Zone{}, nil, err
	}
	if !incomplete && t != "rfid" && t != "ibeacon" {
		if _, err := transform.NewLocalTransformer(zone); err != nil {
			return gen.Zone{}, nil, badRequest(err.Error())
		}
	}
	return zone, payload, nil
}

func normalizeFence(body json.RawMessage, forcedID uuid.UUID) (gen.Fence, []byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return gen.Fence{}, nil, badRequest("invalid fence payload")
	}
	if doc["region"] == nil {
		return gen.Fence{}, nil, badRequest("fence region is required")
	}
	if crs, _ := doc["crs"].(string); crs == "local" && doc["zone_id"] == nil {
		return gen.Fence{}, nil, badRequest("zone_id is required for local fences")
	}
	if forcedID == uuid.Nil {
		if _, ok := doc["id"]; !ok {
			doc["id"] = ids.NewString()
		}
	} else {
		doc["id"] = forcedID.String()
	}
	payload, err := json.Marshal(doc)
	if err != nil {
		return gen.Fence{}, nil, err
	}
	fence, err := decodePayload[gen.Fence](payload)
	if err != nil {
		return gen.Fence{}, nil, badRequest("invalid fence payload")
	}
	if err := validateLocationCRS(fence.Crs); err != nil {
		return gen.Fence{}, nil, err
	}
	if err := validateElevation(fence.ElevationRef); err != nil {
		return gen.Fence{}, nil, err
	}
	if err := nonnegative("radius", fence.Radius); err != nil {
		return gen.Fence{}, nil, err
	}
	if err := nonnegative("extrusion", fence.Extrusion); err != nil {
		return gen.Fence{}, nil, err
	}
	if err := validateExitSettings(fence.ExitTolerance, fence.Timeout, fence.ToleranceTimeout, fence.ExitDelay); err != nil {
		return gen.Fence{}, nil, err
	}
	geographic := fence.Crs == nil || *fence.Crs == "" || *fence.Crs == "EPSG:4326"
	if p, e := fence.Region.AsPoint(); e == nil && p.Type == "Point" {
		if err := validatePoint(p, geographic); err != nil {
			return gen.Fence{}, nil, err
		}
	} else {
		polygon, e := fence.Region.AsPolygon()
		if e != nil {
			return gen.Fence{}, nil, badRequest("invalid fence region")
		}
		if err := validatePolygon(polygon, geographic); err != nil {
			return gen.Fence{}, nil, err
		}
	}
	return fence, payload, nil
}

func validateZoneProperties(raw any) error {
	if raw == nil {
		return nil
	}
	props, ok := raw.(map[string]any)
	if !ok {
		return badRequest("zone properties must be an object")
	}
	_, err := parseProximityResolutionOverrides(props)
	return err
}

func normalizeProvider(body gen.LocationProviderWrite, forcedID string) (gen.LocationProvider, []byte, error) {
	if forcedID != "" {
		body.Id = forcedID
	}
	if strings.TrimSpace(body.Id) == "" || strings.TrimSpace(body.Type) == "" {
		return gen.LocationProvider{}, nil, badRequest("provider id and type are required")
	}
	if !validTechnology(body.Type) {
		return gen.LocationProvider{}, nil, badRequest("unsupported provider technology")
	}
	if err := validateExitSettings(body.ExitTolerance, body.FenceTimeout, body.ToleranceTimeout, body.ExitDelay); err != nil {
		return gen.LocationProvider{}, nil, err
	}
	provider := gen.LocationProvider(body)
	payload, err := json.Marshal(provider)
	return provider, payload, err
}

func normalizeTrackable(body gen.TrackableWrite, forcedID uuid.UUID) (gen.Trackable, []byte, error) {
	if _, err := locating.Compile(body.LocatingRules); err != nil {
		return gen.Trackable{}, nil, badRequest(err.Error())
	}
	id := forcedID
	if id == uuid.Nil {
		if body.Id != nil {
			id = uuid.UUID(*body.Id)
		} else {
			id = ids.NewUUID()
		}
	}
	if body.Type != gen.TrackableWriteTypeOmlox && body.Type != gen.TrackableWriteTypeVirtual {
		return gen.Trackable{}, nil, badRequest("trackable type must be omlox or virtual")
	}
	if err := nonnegative("radius", body.Radius); err != nil {
		return gen.Trackable{}, nil, err
	}
	if err := nonnegative("extrusion", body.Extrusion); err != nil {
		return gen.Trackable{}, nil, err
	}
	if err := validateExitSettings(body.ExitTolerance, body.FenceTimeout, body.ToleranceTimeout, body.ExitDelay); err != nil {
		return gen.Trackable{}, nil, err
	}
	if body.Geometry != nil {
		if err := validatePolygon(*body.Geometry, false); err != nil {
			return gen.Trackable{}, nil, err
		}
	}
	trackable := gen.Trackable{
		ExitDelay:         body.ExitDelay,
		ExitTolerance:     body.ExitTolerance,
		Extrusion:         body.Extrusion,
		FenceTimeout:      body.FenceTimeout,
		Geometry:          body.Geometry,
		Id:                openapi_types.UUID(id),
		LocatingRules:     body.LocatingRules,
		LocationProviders: body.LocationProviders,
		Name:              body.Name,
		Properties:        body.Properties,
		Radius:            body.Radius,
		ToleranceTimeout:  body.ToleranceTimeout,
		Type:              gen.TrackableType(body.Type),
	}
	payload, err := json.Marshal(trackable)
	return trackable, payload, err
}

func validateLocation(location gen.Location) error {
	if strings.TrimSpace(location.ProviderId) == "" || strings.TrimSpace(location.ProviderType) == "" || strings.TrimSpace(location.Source) == "" {
		return badRequest("location entries require provider_id, provider_type, and source")
	}
	if !validTechnology(location.ProviderType) {
		return badRequest("unsupported location provider_type")
	}
	if err := validatePoint(location.Position, locationCRS(location) == "EPSG:4326"); err != nil {
		return err
	}
	if err := validateElevation(location.ElevationRef); err != nil {
		return err
	}
	if err := nonnegative("accuracy", location.Accuracy); err != nil {
		return err
	}
	if err := nonnegative("speed", location.Speed); err != nil {
		return err
	}
	if err := validateLocationCRS(location.Crs); err != nil {
		return err
	}
	return nil
}

func validateLocationCRS(crs *string) error { return validateSupportedCRS(crs) }

func locationCRS(location gen.Location) string {
	if location.Crs == nil {
		return ""
	}
	return strings.TrimSpace(*location.Crs)
}

func cloneLocation(location gen.Location) (gen.Location, error) {
	payload, err := json.Marshal(location)
	if err != nil {
		return gen.Location{}, err
	}
	return decodePayload[gen.Location](payload)
}

func translateDBError(err error) error {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return notFound("resource not found")
	case isConflict(err):
		return &HTTPError{Status: 409, Type: "conflict", Message: "resource already exists"}
	default:
		return err
	}
}

func isConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func badRequest(message string) error {
	return &HTTPError{Status: 400, Type: "bad_request", Message: message}
}

func notFound(message string) error {
	return &HTTPError{Status: 404, Type: "not_found", Message: message}
}

func decodePayload[T any](payload []byte) (T, error) {
	var value T
	err := json.Unmarshal(payload, &value)
	return value, err
}

func uuidParam(id openapi_types.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: uuid.UUID(id), Valid: true}
}

func textParam(value *string) pgtype.Text {
	if value == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *value, Valid: true}
}

func latestLocationKey(providerID, source string) string {
	return fmt.Sprintf("hub:location:%s:%s", providerID, source)
}

func latestTrackableLocationKey(trackableID string) string {
	return fmt.Sprintf("hub:trackable:%s:location", trackableID)
}

func locationAssociatedWithTrackable(location gen.Location, trackableID string) bool {
	if location.Trackables == nil {
		return false
	}
	for _, id := range *location.Trackables {
		if id == trackableID {
			return true
		}
	}
	return false
}

func proximityResolutionStateKey(providerType, providerID string) string {
	return fmt.Sprintf("hub:proximity:%s:%s", providerType, providerID)
}

func dedupLocationKey(location gen.Location) string {
	hasher := sha256.New()
	hashString(hasher, location.ProviderId)
	hashString(hasher, location.ProviderType)
	hashString(hasher, location.Source)
	hashOptionalString(hasher, location.Crs)
	hashOptionalBool(hasher, location.Associated)
	hashOptionalFloat64(hasher, location.Accuracy)
	hashOptionalFloat64(hasher, location.Course)
	hashOptionalString(hasher, enumPtrString(location.ElevationRef))
	hashOptionalFloat64(hasher, location.Floor)
	hashOptionalFloat64(hasher, location.HeadingAccuracy)
	hashOptionalFloat64(hasher, location.MagneticHeading)
	hashPoint(hasher, location.Position)
	hashExtensionProperties(hasher, location.Properties)
	hashOptionalFloat64(hasher, location.Speed)
	hashOptionalTime(hasher, location.TimestampGenerated)
	hashOptionalTime(hasher, location.TimestampSent)
	hashOptionalStringSlice(hasher, location.Trackables)
	hashOptionalFloat64(hasher, location.TrueHeading)
	return dedupKey(hasher.Sum(nil))
}

func dedupKey(payload []byte) string {
	sum := sha256.Sum256(payload)
	return "hub:dedup:" + hex.EncodeToString(sum[:])
}

func enumPtrString[T ~string](value *T) *string {
	if value == nil {
		return nil
	}
	out := string(*value)
	return &out
}

func hashString(h hash.Hash, value string) {
	hashBool(h, true)
	hashBytes(h, []byte(value))
}

func hashOptionalString(h hash.Hash, value *string) {
	hashBool(h, value != nil)
	if value != nil {
		hashBytes(h, []byte(*value))
	}
}

func hashOptionalBool(h hash.Hash, value *bool) {
	hashBool(h, value != nil)
	if value != nil {
		hashBool(h, *value)
	}
}

func hashOptionalFloat64(h hash.Hash, value *float64) {
	hashBool(h, value != nil)
	if value != nil {
		hashUint64(h, math.Float64bits(*value))
	}
}

func hashOptionalTime(h hash.Hash, value *time.Time) {
	hashBool(h, value != nil)
	if value != nil {
		hashInt64(h, value.UTC().UnixNano())
	}
}

func hashOptionalStringSlice(h hash.Hash, values *[]string) {
	hashBool(h, values != nil)
	if values == nil {
		return
	}
	hashLength(h, len(*values))
	for _, value := range *values {
		hashBytes(h, []byte(value))
	}
}

func hashPoint(h hash.Hash, point gen.Point) {
	hashBytes(h, []byte(point.Type))
	raw, err := point.Coordinates.MarshalJSON()
	if err == nil {
		hashBytes(h, raw)
		return
	}
	coords2d, err := point.Coordinates.AsGeoJsonPosition2D()
	if err == nil {
		hashFloat64Slice(h, coords2d)
		return
	}
	coords3d, err := point.Coordinates.AsGeoJsonPosition3D()
	if err == nil {
		hashFloat64Slice(h, coords3d)
		return
	}
	hashBytes(h, nil)
}

func hashFloat64Slice(h hash.Hash, values []float64) {
	hashLength(h, len(values))
	for _, value := range values {
		hashUint64(h, math.Float64bits(value))
	}
}

func hashExtensionProperties(h hash.Hash, properties *gen.ExtensionProperties) {
	hashBool(h, properties != nil)
	if properties == nil {
		return
	}
	hashMapStringAny(h, map[string]any(*properties))
}

func hashMapStringAny(h hash.Hash, value map[string]any) {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	hashLength(h, len(keys))
	for _, key := range keys {
		hashBytes(h, []byte(key))
		hashAny(h, value[key])
	}
}

func hashAny(h hash.Hash, value any) {
	switch typed := value.(type) {
	case nil:
		hashBytes(h, []byte("nil"))
	case bool:
		hashBytes(h, []byte("bool"))
		hashBool(h, typed)
	case string:
		hashBytes(h, []byte("string"))
		hashBytes(h, []byte(typed))
	case float32:
		hashBytes(h, []byte("float32"))
		hashUint32(h, math.Float32bits(typed))
	case float64:
		hashBytes(h, []byte("float64"))
		hashUint64(h, math.Float64bits(typed))
	case int:
		hashBytes(h, []byte("int"))
		hashInt64(h, int64(typed))
	case int8:
		hashBytes(h, []byte("int8"))
		hashInt64(h, int64(typed))
	case int16:
		hashBytes(h, []byte("int16"))
		hashInt64(h, int64(typed))
	case int32:
		hashBytes(h, []byte("int32"))
		hashInt64(h, int64(typed))
	case int64:
		hashBytes(h, []byte("int64"))
		hashInt64(h, typed)
	case uint:
		hashBytes(h, []byte("uint"))
		hashUint64(h, uint64(typed))
	case uint8:
		hashBytes(h, []byte("uint8"))
		hashUint64(h, uint64(typed))
	case uint16:
		hashBytes(h, []byte("uint16"))
		hashUint64(h, uint64(typed))
	case uint32:
		hashBytes(h, []byte("uint32"))
		hashUint64(h, uint64(typed))
	case uint64:
		hashBytes(h, []byte("uint64"))
		hashUint64(h, typed)
	case []any:
		hashBytes(h, []byte("[]any"))
		hashLength(h, len(typed))
		for _, item := range typed {
			hashAny(h, item)
		}
	case map[string]any:
		hashBytes(h, []byte("map[string]any"))
		hashMapStringAny(h, typed)
	case []string:
		hashBytes(h, []byte("[]string"))
		hashLength(h, len(typed))
		for _, item := range typed {
			hashBytes(h, []byte(item))
		}
	default:
		hashBytes(h, []byte("fallback"))
		raw, err := json.Marshal(typed)
		if err != nil {
			hashBytes(h, []byte(fmt.Sprintf("%T", typed)))
			return
		}
		hashBytes(h, raw)
	}
}

func hashBool(h hash.Hash, value bool) {
	var b byte
	if value {
		b = 1
	}
	_, _ = h.Write([]byte{b})
}

func hashBytes(h hash.Hash, value []byte) {
	hashLength(h, len(value))
	if len(value) > 0 {
		_, _ = h.Write(value)
	}
}

func hashLength(h hash.Hash, n int) {
	var buf [binary.MaxVarintLen64]byte
	written := binary.PutUvarint(buf[:], uint64(n))
	_, _ = h.Write(buf[:written])
}

func hashUint32(h hash.Hash, value uint32) {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], value)
	_, _ = h.Write(buf[:])
}

func hashUint64(h hash.Hash, value uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], value)
	_, _ = h.Write(buf[:])
}

func hashInt64(h hash.Hash, value int64) {
	hashUint64(h, uint64(value))
}

func stringSliceValue(values *[]string) []string {
	if values == nil {
		return nil
	}
	return append([]string(nil), (*values)...)
}

func point2D(point gen.Point) ([2]float64, error) {
	coords2d, err := point.Coordinates.AsGeoJsonPosition2D()
	if err == nil && len(coords2d) == 2 {
		return [2]float64{float64(coords2d[0]), float64(coords2d[1])}, nil
	}
	coords3d, err := point.Coordinates.AsGeoJsonPosition3D()
	if err == nil && len(coords3d) >= 2 {
		return [2]float64{float64(coords3d[0]), float64(coords3d[1])}, nil
	}
	return [2]float64{}, errors.New("invalid coordinates")
}

func fenceContainmentForPoint(fence gen.Fence, point [2]float64) (fenceContainment, error) {
	if p, err := fence.Region.AsPoint(); err == nil {
		if p.Type == "Point" {
			center, err := point2D(p)
			if err == nil {
				radius := 0.0
				if fence.Radius != nil {
					radius = float64(*fence.Radius)
				}
				dx := point[0] - center[0]
				dy := point[1] - center[1]
				distance := math.Sqrt(dx*dx + dy*dy)
				if distance <= radius {
					return fenceContainment{Inside: true}, nil
				}
				return fenceContainment{OutsideDistance: distance - radius}, nil
			}
		}
	}
	polygon, err := fence.Region.AsPolygon()
	if err != nil {
		return fenceContainment{}, err
	}
	if len(polygon.Coordinates) == 0 || len(polygon.Coordinates[0]) == 0 {
		return fenceContainment{}, errors.New("empty polygon")
	}
	inside := pointInRing(point, polygon.Coordinates[0])
	distance := math.Inf(1)
	for i, ring := range polygon.Coordinates {
		if i > 0 && pointInRing(point, ring) {
			inside = false
		}
		d, err := pointToRingDistance(point, ring)
		if err != nil {
			return fenceContainment{}, err
		}
		distance = math.Min(distance, d)
	}
	if inside || distance <= 1e-8 {
		return fenceContainment{Inside: true}, nil
	}
	return fenceContainment{OutsideDistance: distance}, nil
}

func fenceContainsPoint(fence gen.Fence, point [2]float64) (bool, error) {
	containment, err := fenceContainmentForPoint(fence, point)
	if err != nil {
		return false, err
	}
	return containment.Inside, nil
}

func pointInRing(point [2]float64, ring []gen.GeoJsonPosition) bool {
	inside := false
	j := len(ring) - 1
	for i := 0; i < len(ring); i++ {
		pi, err := geoPoint(ring[i])
		if err != nil {
			j = i
			continue
		}
		pj, err := geoPoint(ring[j])
		if err != nil {
			j = i
			continue
		}
		intersects := (pi[1] > point[1]) != (pj[1] > point[1]) &&
			point[0] < (pj[0]-pi[0])*(point[1]-pi[1])/(pj[1]-pi[1])+pi[0]
		if intersects {
			inside = !inside
		}
		j = i
	}
	return inside
}

func pointToRingDistance(point [2]float64, ring []gen.GeoJsonPosition) (float64, error) {
	if len(ring) == 0 {
		return 0, errors.New("empty ring")
	}
	minDistance := math.Inf(1)
	last := len(ring) - 1
	for i := 0; i < len(ring); i++ {
		start, err := geoPoint(ring[last])
		if err != nil {
			last = i
			continue
		}
		end, err := geoPoint(ring[i])
		if err != nil {
			last = i
			continue
		}
		distance := pointToSegmentDistance(point, start, end)
		if distance < minDistance {
			minDistance = distance
		}
		last = i
	}
	if math.IsInf(minDistance, 1) {
		return 0, errors.New("ring has no valid coordinates")
	}
	return minDistance, nil
}

func pointToSegmentDistance(point, start, end [2]float64) float64 {
	dx := end[0] - start[0]
	dy := end[1] - start[1]
	if dx == 0 && dy == 0 {
		return math.Sqrt((point[0]-start[0])*(point[0]-start[0]) + (point[1]-start[1])*(point[1]-start[1]))
	}
	t := ((point[0]-start[0])*dx + (point[1]-start[1])*dy) / (dx*dx + dy*dy)
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	closestX := start[0] + t*dx
	closestY := start[1] + t*dy
	dx = point[0] - closestX
	dy = point[1] - closestY
	return math.Sqrt(dx*dx + dy*dy)
}

func geoPoint(pos gen.GeoJsonPosition) ([2]float64, error) {
	coords2d, err := pos.AsGeoJsonPosition2D()
	if err == nil && len(coords2d) == 2 {
		return [2]float64{float64(coords2d[0]), float64(coords2d[1])}, nil
	}
	coords3d, err := pos.AsGeoJsonPosition3D()
	if err == nil && len(coords3d) >= 2 {
		return [2]float64{float64(coords3d[0]), float64(coords3d[1])}, nil
	}
	return [2]float64{}, errors.New("invalid geojson position")
}

func proximityPolicyForZone(zone gen.Zone, defaults proximityResolutionPolicy) (proximityResolutionPolicy, error) {
	policy := defaults
	if zone.Properties == nil {
		return validateProximityResolutionPolicy(policy)
	}
	overrides, err := parseProximityResolutionOverrides(map[string]any(*zone.Properties))
	if err != nil {
		return proximityResolutionPolicy{}, err
	}
	if overrides.EntryConfidenceMin != nil {
		policy.EntryConfidenceMin = *overrides.EntryConfidenceMin
	}
	if overrides.ExitGraceDuration != nil {
		policy.ExitGraceDuration = *overrides.ExitGraceDuration
	}
	if overrides.BoundaryGrace != nil {
		policy.BoundaryGrace = *overrides.BoundaryGrace
	}
	if overrides.MinDwellDuration != nil {
		policy.MinDwellDuration = *overrides.MinDwellDuration
	}
	if overrides.PositionMode != nil {
		policy.PositionMode = *overrides.PositionMode
	}
	if overrides.FallbackRadius != nil {
		policy.FallbackRadius = *overrides.FallbackRadius
	}
	if overrides.StaleStateTTL != nil {
		policy.StaleStateTTL = *overrides.StaleStateTTL
	}
	return validateProximityResolutionPolicy(policy)
}

func parseProximityResolutionOverrides(props map[string]any) (proximityResolutionOverrides, error) {
	raw, ok := props["proximity_resolution"]
	if !ok || raw == nil {
		return proximityResolutionOverrides{}, nil
	}
	doc, ok := raw.(map[string]any)
	if !ok {
		return proximityResolutionOverrides{}, badRequest("zone properties.proximity_resolution must be an object")
	}
	var out proximityResolutionOverrides
	for key, value := range doc {
		switch key {
		case "entry_confidence_min":
			n, err := parseFloatValue(value, "entry_confidence_min")
			if err != nil {
				return proximityResolutionOverrides{}, err
			}
			out.EntryConfidenceMin = &n
		case "exit_grace_duration":
			d, err := parseDurationValue(value, "exit_grace_duration")
			if err != nil {
				return proximityResolutionOverrides{}, err
			}
			out.ExitGraceDuration = &d
		case "boundary_grace_distance":
			n, err := parseFloatValue(value, "boundary_grace_distance")
			if err != nil {
				return proximityResolutionOverrides{}, err
			}
			out.BoundaryGrace = &n
		case "min_dwell_duration":
			d, err := parseDurationValue(value, "min_dwell_duration")
			if err != nil {
				return proximityResolutionOverrides{}, err
			}
			out.MinDwellDuration = &d
		case "position_mode":
			s, ok := value.(string)
			if !ok {
				return proximityResolutionOverrides{}, badRequest("zone properties.proximity_resolution.position_mode must be a string")
			}
			out.PositionMode = &s
		case "fallback_radius":
			n, err := parseFloatValue(value, "fallback_radius")
			if err != nil {
				return proximityResolutionOverrides{}, err
			}
			out.FallbackRadius = &n
		case "stale_state_ttl":
			d, err := parseDurationValue(value, "stale_state_ttl")
			if err != nil {
				return proximityResolutionOverrides{}, err
			}
			out.StaleStateTTL = &d
		}
	}
	return out, nil
}

func validateProximityResolutionPolicy(policy proximityResolutionPolicy) (proximityResolutionPolicy, error) {
	if policy.EntryConfidenceMin < 0 {
		return proximityResolutionPolicy{}, badRequest("proximity resolution entry_confidence_min must be >= 0")
	}
	if policy.ExitGraceDuration < 0 {
		return proximityResolutionPolicy{}, badRequest("proximity resolution exit_grace_duration must be >= 0")
	}
	if policy.BoundaryGrace < 0 {
		return proximityResolutionPolicy{}, badRequest("proximity resolution boundary_grace_distance must be >= 0")
	}
	if policy.MinDwellDuration < 0 {
		return proximityResolutionPolicy{}, badRequest("proximity resolution min_dwell_duration must be >= 0")
	}
	if strings.TrimSpace(policy.PositionMode) == "" {
		return proximityResolutionPolicy{}, badRequest("proximity resolution position_mode is required")
	}
	if policy.PositionMode != "zone_position" {
		return proximityResolutionPolicy{}, badRequest("proximity resolution position_mode must be zone_position")
	}
	if policy.FallbackRadius < 0 {
		return proximityResolutionPolicy{}, badRequest("proximity resolution fallback_radius must be >= 0")
	}
	if policy.StaleStateTTL <= 0 {
		return proximityResolutionPolicy{}, badRequest("proximity resolution stale_state_ttl must be > 0")
	}
	return policy, nil
}

func parseFloatValue(raw any, key string) (float64, error) {
	switch value := raw.(type) {
	case float64:
		return value, nil
	case float32:
		return float64(value), nil
	case int:
		return float64(value), nil
	case int32:
		return float64(value), nil
	case int64:
		return float64(value), nil
	case json.Number:
		n, err := value.Float64()
		if err != nil {
			return 0, badRequest(fmt.Sprintf("zone properties.proximity_resolution.%s must be numeric", key))
		}
		return n, nil
	default:
		return 0, badRequest(fmt.Sprintf("zone properties.proximity_resolution.%s must be numeric", key))
	}
}

func parseDurationValue(raw any, key string) (time.Duration, error) {
	switch value := raw.(type) {
	case string:
		d, err := time.ParseDuration(value)
		if err != nil {
			return 0, badRequest(fmt.Sprintf("zone properties.proximity_resolution.%s must be a valid duration string", key))
		}
		return d, nil
	case float64:
		return time.Duration(value * float64(time.Second)), nil
	case int:
		return time.Duration(value) * time.Second, nil
	case int64:
		return time.Duration(value) * time.Second, nil
	case json.Number:
		n, err := value.Float64()
		if err != nil {
			return 0, badRequest(fmt.Sprintf("zone properties.proximity_resolution.%s must be a duration string or seconds", key))
		}
		return time.Duration(n * float64(time.Second)), nil
	default:
		return 0, badRequest(fmt.Sprintf("zone properties.proximity_resolution.%s must be a duration string or seconds", key))
	}
}

func isProximityZoneType(zoneType string) bool {
	switch strings.ToLower(strings.TrimSpace(zoneType)) {
	case "rfid", "ibeacon":
		return true
	default:
		return false
	}
}

func proximityConfidence(props *gen.ExtensionProperties) (float64, bool) {
	if props == nil {
		return 0, false
	}
	raw, ok := (*props)["confidence"]
	if !ok {
		return 0, false
	}
	n, err := parseFloatValue(raw, "confidence")
	if err != nil {
		return 0, false
	}
	return n, true
}

func proximityStateExpired(state proximityResolutionState, policy proximityResolutionPolicy, now time.Time) bool {
	if state.LastConfirmedAt.IsZero() {
		return true
	}
	if now.Sub(state.LastConfirmedAt) > policy.ExitGraceDuration {
		return true
	}
	return now.Sub(state.LastConfirmedAt) > policy.StaleStateTTL
}

func zonesWithinBoundaryGrace(current gen.Zone, currentPolicy proximityResolutionPolicy, candidate gen.Zone, candidatePolicy proximityResolutionPolicy) bool {
	if current.Position == nil || candidate.Position == nil {
		return false
	}
	currentPoint, err := point2D(*current.Position)
	if err != nil {
		return false
	}
	candidatePoint, err := point2D(*candidate.Position)
	if err != nil {
		return false
	}
	dx := candidatePoint[0] - currentPoint[0]
	dy := candidatePoint[1] - currentPoint[1]
	distance := math.Sqrt(dx*dx + dy*dy)
	margin := math.Max(currentPolicy.BoundaryGrace, candidatePolicy.BoundaryGrace)
	return distance <= zoneRadius(current, currentPolicy)+zoneRadius(candidate, candidatePolicy)+margin
}

func zoneRadius(zone gen.Zone, policy proximityResolutionPolicy) float64 {
	if zone.Radius != nil {
		return float64(*zone.Radius)
	}
	return policy.FallbackRadius
}

func mergeProximityResolutionProperties(props *gen.ExtensionProperties, resolvedZoneID string, sticky bool) *gen.ExtensionProperties {
	out := gen.ExtensionProperties{}
	if props != nil {
		for key, value := range *props {
			out[key] = value
		}
	}
	out["resolution_method"] = "proximity_zone"
	out["resolved_zone_id"] = resolvedZoneID
	out["resolution_policy_version"] = "v1"
	out["sticky"] = sticky
	return &out
}

func fenceGeoJSONProperties(fence gen.Fence, event gen.FenceEvent) map[string]any {
	raw, _ := json.Marshal(fence)
	props := map[string]any{}
	_ = json.Unmarshal(raw, &props)
	delete(props, "region")
	// Keep the fence identity and attributes and add the event's entry/exit context.
	for key, value := range fenceEventProperties(event) {
		if key != "id" && key != "properties" {
			props[key] = value
		}
	}
	props["event_id"] = event.Id
	return props
}
