package ingest

import (
	"encoding/json"
	"strings"

	streampb "github.com/formation-res/open-location-hub/internal/stream/pb"
	"github.com/google/uuid"
)

// ExplicitTrackableProviders is the operator-configured set of multiplexed providers.
type ExplicitTrackableProviders map[string]struct{}

// Requires matches configured provider IDs even if the request supplies whitespace.
func (p ExplicitTrackableProviders) Requires(provider string) bool {
	_, required := p[strings.TrimSpace(provider)]
	return required
}

// ExplicitTrackableID validates the single canonical trackable UUID required by the policy.
func ExplicitTrackableID(trackables []string) (uuid.UUID, bool) {
	if len(trackables) != 1 {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(trackables[0])
	return id, err == nil && id != uuid.Nil && id.String() == trackables[0]
}

// AllowsReplay verifies the explicit trackable against both the client payload and admitted routing fields.
// Records accepted before the policy may have resolved IDs from implicit association.
func (p ExplicitTrackableProviders) AllowsReplay(observation *streampb.Observation) (bool, error) {
	provider := observation.GetProviderId()
	if !p.Requires(provider) {
		return true, nil
	}
	if observation.GetKind() != Location || strings.TrimSpace(provider) != provider {
		return false, nil
	}
	resolved, ok := ExplicitTrackableID(observation.GetResolvedTrackableIds())
	if !ok {
		return false, nil
	}
	var payload struct {
		ProviderID string   `json:"provider_id"`
		Trackables []string `json:"trackables"`
	}
	if err := json.Unmarshal(observation.GetPayloadJson(), &payload); err != nil {
		return false, err
	}
	id, explicit := ExplicitTrackableID(payload.Trackables)
	if !explicit || id != resolved || payload.ProviderID != provider {
		return false, nil
	}
	if normalized := observation.GetNormalizedLocationJson(); len(normalized) != 0 {
		// Decode into a zero value so omitted fields cannot inherit from the original.
		payload.ProviderID, payload.Trackables = "", nil
		if err := json.Unmarshal(normalized, &payload); err != nil {
			return false, err
		}
		id, explicit = ExplicitTrackableID(payload.Trackables)
		return explicit && id == resolved && payload.ProviderID == provider, nil
	}
	return true, nil
}
