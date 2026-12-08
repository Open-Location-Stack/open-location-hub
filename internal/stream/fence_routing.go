package stream

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/hub"
	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
)

const fenceTopologyVersion = 1

func (c *locatingConfiguration) allowsMembership(input *streampb.FenceEvaluation) (bool, error) {
	var location struct {
		ProviderID string `json:"provider_id"`
	}
	if err := json.Unmarshal(input.LocationJson, &location); err != nil {
		return false, fmt.Errorf("decode membership provider: %w", err)
	}
	workspace, matches := c.workspaceForAsset(location.ProviderID, input.TrackableId)
	return matches && workspace == input.GetWorkspaceId() && workspace == c.geometry.fenceOwners[input.FenceId], nil
}

func fenceEvaluations(ctx context.Context, estimate *streampb.MotionEstimate, activeFenceIDs []string, config *locatingConfiguration, processedAt int64) ([]*streampb.FenceEvaluation, error) {
	var location gen.Location
	if err := json.Unmarshal(estimate.LocationJson, &location); err != nil {
		return nil, fmt.Errorf("decode fence routing location: %w", err)
	}
	workspace, matches := config.workspaceForAsset(location.ProviderId, estimate.TrackableId)
	if !matches || workspace != estimate.GetWorkspaceId() {
		return nil, nil
	}
	catalog := config.geometry.catalogForWorkspace(workspace)
	location, projected := catalog.Frame(ctx, location)
	trackable := config.shards[configurationShard(estimate.TrackableId)].trackables[estimate.TrackableId]
	provider := config.shards[configurationShard(location.ProviderId)].providers[location.ProviderId]
	candidates, err := catalog.Candidates(location, trackable)
	if err != nil {
		return nil, err
	}
	if processedAt <= 0 {
		return nil, fmt.Errorf("missing fence evaluation processing time")
	}
	current := make(map[string]struct{}, len(candidates)+len(activeFenceIDs))
	for _, candidate := range candidates {
		current[candidate.Id.String()] = struct{}{}
	}
	for _, id := range activeFenceIDs {
		if _, present := config.geometry.fences[id]; present && config.geometry.fenceOwners[id] != workspace {
			continue
		}
		current[id] = struct{}{}
	}

	locationJSON := estimate.LocationJson
	if projected {
		locationJSON = nil
	}
	records := make([]*streampb.FenceEvaluation, 0, len(current))
	for _, id := range slices.Sorted(maps.Keys(current)) {
		fence, exists, comparable := catalog.Resolve(id, location)
		if exists && !comparable {
			continue
		}
		input := &streampb.FenceEvaluation{
			SchemaVersion: 1, EstimateId: estimate.EventId, OriginHubId: estimate.OriginHubId,
			FenceId: id, TrackableId: estimate.TrackableId, AssetSequence: estimate.Sequence,
			ConfigurationRevision: config.revision, TopologyVersion: fenceTopologyVersion,
			ProcessedAtUnixNano: processedAt,
			WorkspaceId:         workspace,
		}
		if !exists || !hub.FenceFloorMatches(fence, location) {
			input.Action = streampb.FenceEvaluation_ACTION_CANCEL
		} else {
			policy := hub.ResolveFenceRoutingPolicy(fence, trackable, provider)
			input.Action = streampb.FenceEvaluation_ACTION_EVALUATE
			if locationJSON == nil {
				locationJSON, err = json.Marshal(location)
				if err != nil {
					return nil, fmt.Errorf("encode projected location: %w", err)
				}
			}
			input.LocationJson = locationJSON
			input.FenceJson = catalog.Encoded(id, location)
			if input.FenceJson == nil {
				return nil, fmt.Errorf("missing encoded spatial fence %s", id)
			}
			input.TrackableRadius = policy.Radius
			input.TrackableExtrusion = trackable.Extrusion
			input.ExitTolerance = policy.ExitTolerance
			input.FenceTimeoutNanos = policy.FenceTimeoutNanos
			input.ToleranceTimeoutNanos = policy.ToleranceTimeoutNanos
			input.ExitDelayNanos = policy.ExitDelayNanos

		}
		key := fenceMembershipKey(input.OriginHubId, input.FenceId, input.TrackableId)
		cause := append([]byte("fence-evaluation:v1:"), input.EstimateId...)
		id := sha256.Sum256(append(cause, key...))
		input.EventId = id[:]
		records = append(records, input)
	}
	return records, nil
}
