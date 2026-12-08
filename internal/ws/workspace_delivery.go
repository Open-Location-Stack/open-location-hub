package ws

import (
	"context"
	"strings"
	"time"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const workspaceLookupBudget = 250 * time.Millisecond

type workspaceSubscription struct {
	principal *auth.Principal
	provider  string
	expiresAt time.Time
}

func bindSubscription(principal *auth.Principal) (*workspaceSubscription, error) {
	if principal == nil {
		return nil, nil
	}
	scope, ok := principal.Scope()
	if !ok || scope.IsOperator() {
		return nil, nil
	}
	exp, err := jwt.MapClaims(principal.Claims).GetExpirationTime()
	if err != nil || exp == nil || !time.Now().Before(exp.Time) {
		return nil, authErr("subscription token has expired")
	}
	return &workspaceSubscription{principal: principal, provider: scope.ProviderID(), expiresAt: exp.Time}, nil
}

func (s *workspaceSubscription) context(ctx context.Context) context.Context {
	return auth.WithPrincipal(ctx, s.principal)
}

type resourceKey struct {
	workspace string
	kind      string
	id        string
}

// Live ownership checks are shared within a broadcast batch. PostgreSQL
// failures suppress scoped events and a later batch retries fresh lookups.
type workspaceChecks struct {
	ctx      context.Context
	service  *hub.Service
	readable map[resourceKey]bool
	events   map[string][]hub.Event
}

func newWorkspaceChecks(ctx context.Context, service *hub.Service) *workspaceChecks {
	return &workspaceChecks{ctx: ctx, service: service, readable: make(map[resourceKey]bool)}
}

func (c *workspaceChecks) owns(sub *workspaceSubscription, kind, id string) bool {
	if c.service == nil || id == "" || c.ctx.Err() != nil {
		return false
	}
	key := resourceKey{workspace: sub.provider, kind: kind, id: id}
	if allowed, ok := c.readable[key]; ok {
		return allowed
	}
	allowed := c.lookup(sub, kind, id)
	c.readable[key] = allowed
	return allowed
}

func (c *workspaceChecks) lookup(sub *workspaceSubscription, kind, id string) bool {
	ctx := sub.context(c.ctx)
	switch kind {
	case "location_provider":
		if id != sub.provider {
			return false
		}
		_, err := c.service.GetProvider(ctx, id)
		return err == nil
	case "zone_source":
		return c.service.CanReadWorkspaceZoneSource(ctx, id)
	case "fence_foreign_id":
		fences, err := c.service.ListFences(ctx)
		if err != nil {
			return false
		}
		for _, fence := range fences {
			if fence.ForeignId != nil && *fence.ForeignId == id {
				return true
			}
		}
		return false
	}
	resourceID, err := uuid.Parse(id)
	if err != nil {
		return false
	}
	switch kind {
	case "zone":
		_, err = c.service.GetZone(ctx, resourceID)
	case "trackable":
		_, err = c.service.GetTrackable(ctx, resourceID)
	case "fence":
		_, err = c.service.GetFence(ctx, resourceID)
	default:
		return false
	}
	return err == nil
}

func (c *workspaceChecks) allowsFilter(sub *workspaceSubscription, filter any, params map[string]any) bool {
	for _, key := range []string{"provider_id", "source", "zone_id", "fence_id", "foreign_id", "trackable_id", "id", "type", "object_id_1", "object_id_2"} {
		if v, ok := params[key]; ok {
			if _, ok := v.(string); !ok {
				return false
			}
		}
	}
	provider := stringParam(params, "provider_id")
	if provider != "" && provider != sub.provider {
		return false
	}
	allows := func(kind, id string) bool { return id == "" || c.owns(sub, kind, id) }
	switch f := filter.(type) {
	case locationFilter:
		return allows("zone_source", f.Source) && allows("zone", f.ZoneID)
	case motionFilter:
		return allows("trackable", f.ID) && allows("zone", f.ZoneID)
	case fenceFilter:
		return allows("fence", f.FenceID) && allows("fence_foreign_id", f.ForeignID) && allows("trackable", f.TrackableID)
	case metadataFilter:
		if f.Type != "" && !workspaceMetadataType(f.Type) {
			return false
		}
		if f.ID == "" {
			return true
		}
		if f.Type != "" {
			return c.owns(sub, f.Type, f.ID)
		}
		return c.owns(sub, "location_provider", f.ID) || c.owns(sub, "zone", f.ID) || c.owns(sub, "fence", f.ID) || c.owns(sub, "trackable", f.ID)
	case collisionFilter:
		return allows("trackable", f.ObjectID1) && allows("trackable", f.ObjectID2) && allows("zone", f.ZoneID)
	default:
		return true
	}
}

func workspaceMetadataType(kind string) bool {
	switch kind {
	case "location_provider", "zone", "trackable", "fence":
		return true
	default:
		return false
	}
}

func (c *workspaceChecks) visibleEvents(sub *workspaceSubscription, events []hub.Event) []hub.Event {
	if c.events == nil {
		c.events = make(map[string][]hub.Event)
	}
	if visible, ok := c.events[sub.provider]; ok {
		return visible
	}
	// Retain the original batch indexes used by the projection cache.
	visible := make([]hub.Event, len(events))
	for i, event := range events {
		if c.eventVisible(sub, event) {
			visible[i] = event
		}
	}
	c.events[sub.provider] = visible
	return visible
}

func (c *workspaceChecks) eventVisible(sub *workspaceSubscription, event hub.Event) bool {
	if event.ProviderID != "" && event.ProviderID != sub.provider {
		return false
	}
	switch envelope := event.Payload.(type) {
	case hub.LocationEnvelope:
		return c.locationVisible(sub, envelope.Location)
	case hub.ProximityEnvelope:
		return c.owns(sub, "location_provider", envelope.Proximity.ProviderId) && c.owns(sub, "zone_source", envelope.Proximity.Source)
	case hub.TrackableMotionEnvelope:
		if !c.locationVisible(sub, envelope.Motion.Location) || !c.owns(sub, "trackable", envelope.Motion.Id) {
			return false
		}
		return envelope.Original == nil || (envelope.Original.Id == envelope.Motion.Id && c.locationVisible(sub, envelope.Original.Location))
	case hub.FenceEventEnvelope:
		return c.fenceVisible(sub, envelope)
	case hub.CollisionEnvelope:
		participants := envelope.Event.Collisions
		return envelope.WorkspaceID == sub.provider && len(participants) == 2 && participants[0].Id != participants[1].Id &&
			c.owns(sub, "location_provider", event.ProviderID) &&
			c.owns(sub, "trackable", participants[0].Id.String()) && c.owns(sub, "trackable", participants[1].Id.String())
	case hub.MetadataChange:
		if !workspaceMetadataType(envelope.Type) {
			return false
		}
		if envelope.Operation == "delete" {
			return envelope.DeletedFromWorkspace(sub.provider)
		}
		if envelope.Operation != "create" && envelope.Operation != "update" {
			return false
		}
		return c.owns(sub, envelope.Type, envelope.ID)
	}
	return false
}

func (c *workspaceChecks) locationVisible(sub *workspaceSubscription, loc gen.Location) bool {
	if !c.owns(sub, "location_provider", loc.ProviderId) || !c.trackablesVisible(sub, loc.Trackables) {
		return false
	}
	if loc.Crs != nil {
		if crs := strings.TrimSpace(*loc.Crs); crs != "" && crs != "local" {
			return true
		}
	}
	return c.owns(sub, "zone_source", loc.Source)
}

func (c *workspaceChecks) fenceVisible(sub *workspaceSubscription, envelope hub.FenceEventEnvelope) bool {
	event := envelope.Event
	if event.ProviderId == nil || !c.owns(sub, "location_provider", *event.ProviderId) ||
		event.FenceId != envelope.Fence.Id || !c.owns(sub, "fence", event.FenceId.String()) {
		return false
	}
	if event.TrackableId != nil && !c.owns(sub, "trackable", *event.TrackableId) {
		return false
	}
	if envelope.Fence.ZoneId != nil && !c.owns(sub, "zone_source", *envelope.Fence.ZoneId) {
		return false
	}
	if envelope.Fence.Crs != nil && strings.TrimSpace(*envelope.Fence.Crs) == "local" && envelope.Fence.ZoneId == nil {
		return false
	}
	return c.trackablesVisible(sub, event.Trackables)
}

func (c *workspaceChecks) trackablesVisible(sub *workspaceSubscription, trackables *gen.StringIdList) bool {
	if trackables != nil {
		for _, id := range *trackables {
			if !c.owns(sub, "trackable", id) {
				return false
			}
		}
	}
	return true
}
