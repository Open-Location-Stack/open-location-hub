package hub

import (
	"context"
	"hash/fnv"
	"reflect"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/ingest"
)

// Candidate updates are serialized per trackable, not across the whole hub.
// Provider/source queue ordering and event-time comparisons jointly prevent an
// older sample from replacing a newer one, even across concurrent transports.
func (s *Service) processTrackableCandidate(ctx context.Context, id string, location gen.Location) error {
	lock := s.trackableSelectionLock(id)
	lock.Lock()
	defer lock.Unlock()
	trackable := gen.Trackable{}
	if s.metadata != nil || s.queries != nil {
		if item, err := s.trackableByID(ctx, id); err == nil {
			trackable = item
		} else {
			return nil
		}
	}
	state := s.processingState()
	ttl := s.cfg.LocationTTL
	if location.ProviderType == "rfid" || location.ProviderType == "ibeacon" {
		if s.cfg.ProximityTTL > 0 {
			ttl = s.cfg.ProximityTTL
		}
	}
	candidates := state.updateTrackableCandidate(id, location, ttl)
	return s.applyTrackableSelection(ctx, id, trackable, candidates, false)
}

func (s *Service) trackableSelectionLock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &s.selectionLocks[h.Sum32()%uint32(len(s.selectionLocks))]
}

// ReprocessTrackable re-evaluates retained provider observations after a metadata
// write. It preserves the provider data and emits events only for changed output.
func (s *Service) ReprocessTrackable(ctx context.Context, id gen.TrackableId) error {
	lock := s.trackableSelectionLock(id.String())
	lock.Lock()
	defer lock.Unlock()
	trackable, err := s.GetTrackable(ctx, id)
	if err != nil {
		return err
	}
	state := s.processingState()
	candidates := state.seedTrackableCandidates(trackable, s.cfg.ExplicitTrackableProviders)
	if workspace := trackableWorkspace(ctx); workspace.Valid {
		candidates = slices.DeleteFunc(candidates, func(candidate expiringLocation) bool { return candidate.value.ProviderId != workspace.String })
	}
	return s.applyTrackableSelection(ctx, id.String(), trackable, candidates, true)
}

func (s *Service) applyTrackableSelection(ctx context.Context, id string, trackable gen.Trackable, candidates []expiringLocation, force bool) error {
	rules, err := s.rulesForTrackable(trackable)
	if err != nil {
		return err
	}
	state := s.processingState()
	if len(candidates) == 0 {
		if force {
			s.clearTrackableRuntime(id)
		}
		return nil
	}
	// Sorting makes equal-priority/time selection deterministic. Prefer an existing
	// selection on an exact tie so queue interleaving cannot cause oscillation.
	sort.Slice(candidates, func(i, j int) bool {
		return latestLocationKey(candidates[i].value.ProviderId, candidates[i].value.Source) < latestLocationKey(candidates[j].value.ProviderId, candidates[j].value.Source)
	})
	previous, hadPrevious := state.trackableInput(id)
	now := state.nowUTC()
	var selected expiringLocation
	bestPriority := -1.0
	for _, candidate := range candidates {
		provider := gen.LocationProvider{}
		if s.metadata != nil || s.queries != nil {
			provider, _ = s.providerByID(ctx, candidate.value.ProviderId)
		}
		priority := rules.Priority(candidate.value, provider, now)
		newer := candidateTime(candidate).After(candidateTime(selected))
		equal := candidateTime(candidate).Equal(candidateTime(selected))
		previousCandidate := hadPrevious && dedupLocationKey(candidate.value) == dedupLocationKey(previous.value)
		if priority > bestPriority || priority == bestPriority && (newer || equal && previousCandidate) {
			selected = candidate
			bestPriority = priority
		}
	}
	sameInput := hadPrevious && dedupLocationKey(previous.value) == dedupLocationKey(selected.value)
	if sameInput && !force {
		return nil
	}
	// Without rules, an update must be strictly newer to move the trackable.
	if !force && len(rules) == 0 && hadPrevious && !candidateTime(selected).After(candidateTime(previous)) {
		return nil
	}
	selectedInput := selected
	selected.value.Trackables = &gen.StringIdList{id}
	associated := true
	selected.value.Associated = &associated
	stage := s.decisionStage
	if stage == nil {
		stage = passthroughDecisionStage{}
	}
	var results []decisionLocationResult
	if sameInput && force {
		unchanged, ok := state.GetTrackableLocation(latestTrackableLocationKey(id))
		if ok {
			results = []decisionLocationResult{{Location: unchanged, Emit: true}}
		}
	}
	if results == nil {
		results, err = stage.Process(ctx, selected.value)
		if err != nil {
			return err
		}
	}
	for _, result := range results {
		remaining := selected.expiresAt.Sub(now)
		state.SetTrackableLocation(latestTrackableLocationKey(id), result.Location, remaining)
		motion := gen.TrackableMotion{Id: id, Location: result.Location, Name: trackable.Name, Geometry: trackable.Geometry, Extrusion: trackable.Extrusion, Properties: trackable.Properties}
		if trackable.Radius != nil {
			motion.Geometry = circularGeometry(result.Location, trackableRadius(trackable))
		}
		previousMotion, hasMotion := state.GetMotion(id)
		changed := !hasMotion || !reflect.DeepEqual(previousMotion, motion)
		state.SetMotion(id, motion, remaining)
		if s.bus != nil {
			if force && !changed {
				// Re-evaluate containment (e.g. after a fence edit), without
				// replaying motion or collision continuation notifications.
				if !s.UsesDurableIngress() {
					if err := s.publishFenceEvents(ctx, result.Location); err != nil {
						return err
					}
				}
				continue
			}
			if err := s.publishSelectedTrackable(ctx, result.Location, result.Emit); err != nil {
				return err
			}
		}
	}
	state.setTrackableInput(id, selectedInput)
	return nil
}

func candidateTime(candidate expiringLocation) time.Time {
	if at := locationTime(candidate.value); !at.IsZero() {
		return at
	}
	return candidate.receivedAt
}

func (s *Service) publishSelectedTrackable(ctx context.Context, location gen.Location, emit bool) error {
	if !s.UsesDurableIngress() {
		if err := s.publishFenceEvents(ctx, location); err != nil {
			return err
		}
	}
	variants, err := s.locationVariants(ctx, location)
	if err != nil {
		return err
	}
	originals, err := s.buildTrackableMotionsForLocation(ctx, location)
	if err != nil {
		return err
	}
	for _, variant := range []struct {
		location *gen.Location
		scope    EventScope
	}{{variants.Local, ScopeLocal}, {variants.WGS84, ScopeEPSG4326}} {
		if variant.location == nil {
			continue
		}
		motions, err := s.buildTrackableMotionsForLocation(ctx, *variant.location)
		if err != nil {
			return err
		}
		if emit {
			if err := s.publishTrackableMotionEvents(variant.location.ProviderId, variant.scope, motions, originals); err != nil {
				return err
			}
			originals = nil
		}
		if variant.scope == ScopeEPSG4326 && !s.UsesDurableIngress() {
			if err := s.enqueueCollisionWork(ctx, motions); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *ProcessingState) updateTrackableCandidate(id string, location gen.Location, ttl time.Duration) []expiringLocation {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	value := expiringLocation{value: location, receivedAt: now, expiresAt: now.Add(ttl)}
	s.retainTrackableCandidateLocked(id, value, now)
	candidates := s.trackableCandidates[id]
	out := make([]expiringLocation, 0, len(candidates))
	for key, item := range candidates {
		if !item.expiresAt.After(now) {
			delete(candidates, key)
			continue
		}
		out = append(out, item)
	}
	return out
}

func (s *ProcessingState) retainTrackableCandidateLocked(id string, value expiringLocation, now time.Time) {
	candidates := s.trackableCandidates[id]
	if candidates == nil {
		candidates = map[string]expiringLocation{}
		s.trackableCandidates[id] = candidates
	}
	key := latestLocationKey(value.value.ProviderId, value.value.Source)
	old, exists := candidates[key]
	if !exists || !old.expiresAt.After(now) || !candidateTime(value).Before(candidateTime(old)) {
		candidates[key] = value
	}
}

func (s *ProcessingState) retainStreamTrackableCandidates(location gen.Location, appended time.Time, ttl time.Duration) {
	ids := stringSliceValue(location.Trackables)
	if len(ids) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	value := expiringLocation{value: location, receivedAt: appended, expiresAt: appended.Add(ttl)}
	for _, id := range ids {
		s.retainTrackableCandidateLocked(id, value, now)
	}
}

func (s *ProcessingState) trackableInput(id string) (expiringLocation, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.trackableInputs[id]
	return item, ok && item.expiresAt.After(s.nowUTC())
}
func (s *ProcessingState) setTrackableInput(id string, location expiringLocation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trackableInputs[id] = location
}

func (s *ProcessingState) seedTrackableCandidates(trackable gen.Trackable, policy ingest.ExplicitTrackableProviders) []expiringLocation {
	s.mu.Lock()
	defer s.mu.Unlock()
	candidates := s.trackableLocationCandidatesLocked(trackable, true, policy)
	s.trackableCandidates[trackable.Id.String()] = candidates
	out := make([]expiringLocation, 0, len(candidates))
	for _, item := range candidates {
		out = append(out, item)
	}
	return out
}

func (s *ProcessingState) listTrackableLocationCandidates(trackable gen.Trackable, policy ingest.ExplicitTrackableProviders) []gen.Location {
	s.mu.RLock()
	defer s.mu.RUnlock()
	candidates := s.trackableLocationCandidatesLocked(trackable, false, policy)
	locations := make([]gen.Location, 0, len(candidates))
	for _, item := range candidates {
		locations = append(locations, item.value)
	}
	return locations
}

func (s *ProcessingState) trackableLocationCandidatesLocked(trackable gen.Trackable, assignedOnly bool, policy ingest.ExplicitTrackableProviders) map[string]expiringLocation {
	id := trackable.Id.String()
	providers := stringSliceValue(trackable.LocationProviders)
	now := s.nowUTC()
	retained := s.trackableCandidates[id]
	candidates := make(map[string]expiringLocation, len(retained))
	for key, item := range retained {
		if policy.Requires(item.value.ProviderId) {
			candidateID, explicit := ingest.ExplicitTrackableID(stringSliceValue(item.value.Trackables))
			if !explicit || candidateID != trackable.Id {
				continue
			}
		}
		if item.expiresAt.After(now) && (!assignedOnly || slices.Contains(providers, item.value.ProviderId)) {
			candidates[key] = item
		}
	}
	for _, providerID := range providers {
		for key := range s.providerLocationKeys[providerID] {
			if _, ok := candidates[key]; ok {
				continue
			}
			item := s.latestLocations[key]
			if !item.expiresAt.After(now) {
				continue
			}
			if policy.Requires(providerID) {
				candidateID, explicit := ingest.ExplicitTrackableID(stringSliceValue(item.value.Trackables))
				if !explicit || candidateID != trackable.Id {
					continue
				}
			} else if len(stringSliceValue(item.value.Trackables)) != 0 && !locationAssociatedWithTrackable(item.value, id) {
				continue
			}
			candidates[key] = item
		}
	}
	return candidates
}
