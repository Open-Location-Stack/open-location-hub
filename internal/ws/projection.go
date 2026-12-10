package ws

import (
	"context"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
)

type subscriptionProjector interface {
	ProjectLocation(context.Context, gen.Location, string, string) (gen.Location, error)
	ProjectMotion(context.Context, gen.TrackableMotion, string, string) (gen.TrackableMotion, error)
	ProjectCollision(context.Context, gen.CollisionEvent, string, string) (gen.CollisionEvent, error)
}

type projectionKey struct {
	index     int
	crs       string
	zone      string
	workspace string
}

type projectionResult struct {
	event hub.Event
	ok    bool
}

// One cache belongs to one broadcast batch and is shared by its connections.
// Event indexes are only meaningful within that batch; nothing survives it.
type projectionCache struct {
	projector        subscriptionProjector
	streaming        bool
	workspaceContext context.Context
	results          map[projectionKey]projectionResult
}

func newProjectionCache(projector subscriptionProjector, streaming bool) *projectionCache {
	return &projectionCache{projector: projector, streaming: streaming, workspaceContext: context.Background(), results: make(map[projectionKey]projectionResult)}
}

func projectionParams(filter any) (string, string) {
	switch f := filter.(type) {
	case locationFilter:
		return f.CRS, f.ZoneID
	case motionFilter:
		return f.CRS, f.ZoneID
	case collisionFilter:
		return f.CRS, f.ZoneID
	}
	return "", ""
}

// Select and filter one observation variant before projecting. CRS and target
// zone are output parameters, not filters on the observation's source zone.
func projectSubscription(sub subscription, events []hub.Event, cache *projectionCache) (subscription, []hub.Event) {
	crs, zone := projectionParams(sub.filter)
	if crs == "" {
		crs = "EPSG:4326"
	}
	native := crs == "local" && zone == ""
	ctx := context.Background()
	workspace := ""
	if sub.workspace != nil {
		workspace = sub.workspace.provider
		ctx = sub.workspace.context(cache.workspaceContext)
	}
	switch f := sub.filter.(type) {
	case locationFilter:
		f.CRS, f.ZoneID = "", ""
		sub.filter = f
	case motionFilter:
		f.CRS, f.ZoneID = "", ""
		sub.filter = f
	case collisionFilter:
		f.CRS, f.ZoneID = "", ""
		sub.filter = f
	default:
		return sub, events
	}
	out := make([]hub.Event, 0, len(events))
	for i, event := range events {
		if !matchesProjectionInput(sub, event, native, cache.streaming) {
			continue
		}
		key := projectionKey{index: i, crs: crs, zone: zone, workspace: workspace}
		result, exists := cache.results[key]
		if !exists {
			result = cache.project(ctx, event, crs, zone, native)
			cache.results[key] = result
		}
		if result.ok {
			out = append(out, result.event)
		}
	}
	return sub, out
}

func matchesProjectionInput(sub subscription, event hub.Event, native, streaming bool) bool {
	// Kafka delivery publishes one native position. The direct runtime
	// supplies a separate world variant for projected subscriptions.
	positionVariant := event.Scope == hub.ScopeEPSG4326 || streaming && event.Native
	switch sub.topic {
	case topicLocationUpdates, topicLocationGeoJSON:
		if event.Kind != hub.EventLocation || native && !event.Native || !native && !positionVariant {
			return false
		}
		envelope, ok := event.Payload.(hub.LocationEnvelope)
		return ok && matchLocation(sub.filter.(locationFilter), envelope.Location)
	case topicTrackableMotions:
		if event.Kind != hub.EventTrackableMotion || native && !event.Native || !native && !positionVariant {
			return false
		}
		envelope, ok := event.Payload.(hub.TrackableMotionEnvelope)
		if !ok {
			return false
		}
		motion := envelope.Motion
		if native && envelope.Original != nil {
			motion = *envelope.Original
		}
		return matchMotion(sub.filter.(motionFilter), motion)
	case topicCollisionEvents:
		envelope, ok := event.Payload.(hub.CollisionEnvelope)
		return event.Kind == hub.EventCollisionEvent && ok && matchCollision(sub.filter.(collisionFilter), envelope.Event)
	default:
		return false
	}
}

func (c *projectionCache) project(ctx context.Context, event hub.Event, crs, zone string, native bool) projectionResult {
	switch envelope := event.Payload.(type) {
	case hub.LocationEnvelope:
		if crs == "EPSG:4326" && zone == "" && envelope.Location.Crs != nil && *envelope.Location.Crs == crs && envelope.GeoJSON.Type == "FeatureCollection" {
			return projectionResult{event: event, ok: true}
		}
		loc, err := c.projector.ProjectLocation(ctx, envelope.Location, crs, zone)
		if err != nil {
			return projectionResult{}
		}
		event.Payload = hub.LocationEnvelope{Location: loc, GeoJSON: hub.LocationGeoJSON(loc)}
	case hub.TrackableMotionEnvelope:
		motion := envelope.Motion
		if crs == "EPSG:4326" && zone == "" && motion.Location.Crs != nil && *motion.Location.Crs == crs && motion.Geometry == nil {
			return projectionResult{event: event, ok: true}
		}
		if native && envelope.Original != nil {
			motion = *envelope.Original
		}
		motion, err := c.projector.ProjectMotion(ctx, motion, crs, zone)
		if err != nil {
			return projectionResult{}
		}
		event.Payload = hub.TrackableMotionEnvelope{Motion: motion}
	case hub.CollisionEnvelope:
		if crs == "EPSG:4326" && zone == "" && event.Scope == hub.ScopeEPSG4326 {
			return projectionResult{event: event, ok: true}
		}
		collision, err := c.projector.ProjectCollision(ctx, envelope.Event, crs, zone)
		if err != nil {
			return projectionResult{}
		}
		event.Payload = hub.CollisionEnvelope{Event: collision, WorkspaceID: envelope.WorkspaceID}
	}
	return projectionResult{event: event, ok: true}
}
