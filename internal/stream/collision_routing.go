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

func localCollisionSample(ctx context.Context, estimate *streampb.MotionEstimate, cfg *locatingConfiguration, providers map[string]struct{}, at time.Time, ttl time.Duration) (*streampb.CollisionSample, bool, error) {
	var location gen.Location
	if err := json.Unmarshal(estimate.LocationJson, &location); err != nil {
		return nil, false, fmt.Errorf("decode collision location: %w", err)
	}
	workspace, matches := cfg.workspaceForAsset(location.ProviderId, estimate.TrackableId)
	if !matches || workspace != estimate.GetWorkspaceId() {
		return nil, false, nil
	}
	_, enabled := providers[location.ProviderId]
	if !enabled {
		return nil, true, nil
	}
	location, projected := cfg.geometry.catalogForWorkspace(workspace).Frame(ctx, location)
	trackable, found := cfg.shards[configurationShard(estimate.TrackableId)].trackables[estimate.TrackableId]
	if !found {
		return nil, true, nil
	}
	position, ok := hub.CollisionEarthPosition(location)
	if !ok {
		return nil, true, nil
	}
	provider := cfg.shards[configurationShard(location.ProviderId)].providers[location.ProviderId]
	policy := hub.ResolveCollisionAssetPolicy(trackable, provider)
	reach := policy.Radius + policy.ExitTolerance
	if math.IsNaN(reach) || math.IsInf(reach, 0) || reach < 0 || reach > collisionMaxReachMeters {
		return nil, true, nil
	}
	payload := estimate.LocationJson
	if projected {
		var err error
		payload, err = json.Marshal(location)
		if err != nil {
			return nil, false, err
		}
	}
	sample := &streampb.CollisionSample{
		EstimateId: estimate.EventId, OriginHubId: estimate.OriginHubId, TrackableId: estimate.TrackableId,
		Sequence: estimate.Sequence, ConfigurationRevision: cfg.revision, ProcessedAtUnixNano: at.UnixNano(),
		ExpiresAtUnixNano: at.Add(ttl).UnixNano(), LocationJson: payload, EcefMeters: position[:],
		RadiusMeters: policy.Radius, ExtrusionMeters: trackable.Extrusion, ExitToleranceMeters: policy.ExitTolerance,
		ToleranceTimeoutNanos: policy.ToleranceTimeoutNanos, ExitDelayNanos: policy.ExitDelayNanos, Eligible: true,
		WorkspaceId: workspace,
	}
	if policy.Radius == 0 && trackable.Geometry != nil {
		var err error
		sample.GeometryJson, err = json.Marshal(trackable.Geometry)
		if err != nil {
			return nil, false, err
		}
	}
	return sample, true, nil
}

// Legacy sample and deadline keys use the canonical trackable UUID directly.
func collisionAssetKey(workspace, trackable string) string {
	if workspace == "" {
		return trackable
	}
	key := appendKeyPart([]byte{0}, workspace)
	return string(appendKeyPart(key, trackable))
}

func sampleAssetKey(sample *streampb.CollisionSample) string {
	return collisionAssetKey(sample.WorkspaceId, sample.TrackableId)
}

// Collision samples can remain active after their original configuration revision.
func (c *locatingConfiguration) allowsCollisionSample(sample *streampb.CollisionSample) bool {
	if sample.ConfigurationRevision > c.revision {
		return false
	}
	if _, exists := c.shards[configurationShard(sample.TrackableId)].trackables[sample.TrackableId]; !exists {
		return false
	}
	var location struct {
		ProviderID string `json:"provider_id"`
	}
	if err := json.Unmarshal(sample.LocationJson, &location); err != nil {
		return false
	}
	workspace, matches := c.workspaceForAsset(location.ProviderID, sample.TrackableId)
	return matches && workspace == sample.WorkspaceId
}

func (c *locatingConfiguration) allowsCollisionPair(pair *collisionPair) bool {
	return c.allowsCollisionSample(pair.left.sample) && c.allowsCollisionSample(pair.right.sample)
}

func collisionPairKey(left, right *streampb.CollisionSample) []byte {
	key := appendKeyPart(nil, left.OriginHubId)
	key = appendKeyPart(key, left.TrackableId)
	key = appendKeyPart(key, right.TrackableId)
	if left.WorkspaceId != "" {
		key = appendKeyPart(key, left.WorkspaceId)
	}
	return key
}

func collisionPairVersionID(left, right *streampb.CollisionSample) []byte {
	id := sha256.New()
	id.Write([]byte("collision-pair:v1:"))
	id.Write(collisionPairKey(left, right))
	id.Write(left.EstimateId)
	id.Write(right.EstimateId)
	return id.Sum(nil)
}
