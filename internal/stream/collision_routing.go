package stream

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
)

const collisionTopologyVersion = 2
const collisionMaxReachMeters = 1000

func localCollisionSample(ctx context.Context, estimate *streampb.MotionEstimate, cfg *locatingConfiguration, providers map[string]struct{}, at time.Time, ttl time.Duration) (*streampb.CollisionSample, error) {
	var location gen.Location
	if err := json.Unmarshal(estimate.LocationJson, &location); err != nil {
		return nil, fmt.Errorf("decode collision location: %w", err)
	}
	_, enabled := providers[location.ProviderId]
	if !enabled {
		return nil, nil
	}
	workspace, matches := cfg.workspaceForAsset(location.ProviderId, estimate.TrackableId)
	if !matches || workspace != "" || estimate.GetWorkspaceId() != "" {
		// The current collision cell keys have no workspace component.
		return nil, nil
	}
	location, projected := cfg.geometry.catalog.Frame(ctx, location)
	trackable, found := cfg.shards[configurationShard(estimate.TrackableId)].trackables[estimate.TrackableId]
	if !found {
		return nil, nil
	}
	position, ok := hub.CollisionEarthPosition(location)
	if !ok {
		return nil, nil
	}
	provider := cfg.shards[configurationShard(location.ProviderId)].providers[location.ProviderId]
	policy := hub.ResolveCollisionAssetPolicy(trackable, provider)
	reach := policy.Radius + policy.ExitTolerance
	if math.IsNaN(reach) || math.IsInf(reach, 0) || reach < 0 || reach > collisionMaxReachMeters {
		return nil, nil
	}
	payload := estimate.LocationJson
	if projected {
		var err error
		payload, err = json.Marshal(location)
		if err != nil {
			return nil, err
		}
	}
	sample := &streampb.CollisionSample{
		EstimateId: estimate.EventId, OriginHubId: estimate.OriginHubId, TrackableId: estimate.TrackableId,
		Sequence: estimate.Sequence, ConfigurationRevision: cfg.revision, ProcessedAtUnixNano: at.UnixNano(),
		ExpiresAtUnixNano: at.Add(ttl).UnixNano(), LocationJson: payload, EcefMeters: position[:],
		RadiusMeters: policy.Radius, ExtrusionMeters: trackable.Extrusion, ExitToleranceMeters: policy.ExitTolerance,
		ToleranceTimeoutNanos: policy.ToleranceTimeoutNanos, ExitDelayNanos: policy.ExitDelayNanos, Eligible: true,
	}
	if policy.Radius == 0 && trackable.Geometry != nil {
		var err error
		sample.GeometryJson, err = json.Marshal(trackable.Geometry)
		if err != nil {
			return nil, err
		}
	}
	return sample, nil
}

func collisionPairKey(left, right *streampb.CollisionSample) []byte {
	key := appendKeyPart(nil, left.OriginHubId)
	key = appendKeyPart(key, left.TrackableId)
	return appendKeyPart(key, right.TrackableId)
}

func collisionPairVersionID(left, right *streampb.CollisionSample) []byte {
	id := sha256.New()
	id.Write([]byte("collision-pair:v1:"))
	id.Write(collisionPairKey(left, right))
	id.Write(left.EstimateId)
	id.Write(right.EstimateId)
	return id.Sum(nil)
}
