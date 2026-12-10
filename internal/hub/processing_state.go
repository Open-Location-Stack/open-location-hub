package hub

import (
	"context"
	"sync"
	"time"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
)

type expiringLocation struct {
	receivedAt time.Time
	value      gen.Location
	expiresAt  time.Time
}

type expiringProximityState struct {
	value     proximityResolutionState
	expiresAt time.Time
}

type expiringMotion struct {
	value     gen.TrackableMotion
	expiresAt time.Time
}

type expiringCollisionState struct {
	value     activeCollisionState
	expiresAt time.Time
}

type expiringKalmanTrack struct {
	value     kalmanTrackState
	expiresAt time.Time
}

type expiringFenceMembership struct {
	timers    exitTimers
	entryTime time.Time
	fence     gen.Fence
	location  gen.Location

	expiresAt time.Time
}

// ProcessingState keeps transient decision state in memory.
type ProcessingState struct {
	mu                      sync.RWMutex
	now                     func() time.Time
	dedup                   map[string]time.Time
	latestLocations         map[string]expiringLocation
	providerLocationKeys    map[string]map[string]struct{}
	trackableCandidates     map[string]map[string]expiringLocation
	trackableInputs         map[string]expiringLocation
	latestTrackableLocation map[string]expiringLocation
	proximity               map[string]expiringProximityState
	fenceMembership         map[string]map[string]expiringFenceMembership
	motions                 map[string]expiringMotion
	collisionMotions        map[string]expiringMotion
	collisionIndex          collisionSpatialIndex
	collisions              map[string]expiringCollisionState
	collisionPairs          map[string]map[string]struct{}
	kalmanTracks            map[string]expiringKalmanTrack
}

// NewProcessingState constructs an empty in-memory transient state store.
func NewProcessingState(now func() time.Time) *ProcessingState {
	if now == nil {
		now = time.Now
	}
	return &ProcessingState{
		now:                     now,
		dedup:                   map[string]time.Time{},
		latestLocations:         map[string]expiringLocation{},
		providerLocationKeys:    map[string]map[string]struct{}{},
		trackableCandidates:     map[string]map[string]expiringLocation{},
		trackableInputs:         map[string]expiringLocation{},
		latestTrackableLocation: map[string]expiringLocation{},
		proximity:               map[string]expiringProximityState{},
		fenceMembership:         map[string]map[string]expiringFenceMembership{},
		motions:                 map[string]expiringMotion{},
		collisionMotions:        map[string]expiringMotion{},
		collisionIndex:          newCollisionSpatialIndex(nil),
		collisions:              map[string]expiringCollisionState{},
		collisionPairs:          map[string]map[string]struct{}{},
		kalmanTracks:            map[string]expiringKalmanTrack{},
	}
}

func (s *ProcessingState) nowUTC() time.Time {
	return s.now().UTC()
}

func (s *ProcessingState) Deduplicate(key string, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	if expiresAt, ok := s.dedup[key]; ok && expiresAt.After(now) {
		return false
	}
	s.dedup[key] = now.Add(ttl)
	return true
}

func (s *ProcessingState) SetLatestLocation(key string, value gen.Location, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	item := expiringLocation{value: value, receivedAt: now, expiresAt: now.Add(ttl)}
	if old, ok := s.latestLocations[key]; ok && old.expiresAt.After(now) && candidateTime(item).Before(candidateTime(old)) {
		return false
	}
	if old, ok := s.latestLocations[key]; ok && old.value.ProviderId != value.ProviderId {
		s.deleteLatestLocationLocked(key)
	}
	s.latestLocations[key] = item
	keys := s.providerLocationKeys[value.ProviderId]
	if keys == nil {
		keys = make(map[string]struct{})
		s.providerLocationKeys[value.ProviderId] = keys
	}
	keys[key] = struct{}{}
	return true
}

// GetLatestProviderLocation returns the newest unexpired observation across a
// provider's sources without scanning other providers' locations.
func (s *ProcessingState) GetLatestProviderLocation(providerID string) (gen.Location, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.nowUTC()
	var latest gen.Location
	found := false
	for key := range s.providerLocationKeys[providerID] {
		item := s.latestLocations[key]
		if item.expiresAt.After(now) && (!found || locationTime(item.value).After(locationTime(latest))) {
			latest = item.value
			found = true
		}
	}
	return latest, found
}

// Caller holds mu. All removals keep the provider index in step with state.
func (s *ProcessingState) deleteLatestLocationLocked(key string) {
	item, ok := s.latestLocations[key]
	if !ok {
		return
	}
	delete(s.latestLocations, key)
	keys := s.providerLocationKeys[item.value.ProviderId]
	delete(keys, key)
	if len(keys) == 0 {
		delete(s.providerLocationKeys, item.value.ProviderId)
	}
}

func (s *ProcessingState) GetLatestLocation(key string) (gen.Location, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.latestLocations[key]
	if !ok || !item.expiresAt.After(s.nowUTC()) {
		s.deleteLatestLocationLocked(key)
		return gen.Location{}, false
	}
	return item.value, true
}

func (s *ProcessingState) DeleteLatestLocation(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteLatestLocationLocked(key)
}

func (s *ProcessingState) ListLatestLocations() []gen.Location {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	locations := make([]gen.Location, 0, len(s.latestLocations))
	for key, item := range s.latestLocations {
		if !item.expiresAt.After(now) {
			s.deleteLatestLocationLocked(key)
			continue
		}
		locations = append(locations, item.value)
	}
	return locations
}

func (s *ProcessingState) listLatestProviderLocations(providerID string) []gen.Location {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.nowUTC()
	keys := s.providerLocationKeys[providerID]
	locations := make([]gen.Location, 0, len(keys))
	for key := range keys {
		item := s.latestLocations[key]
		if item.expiresAt.After(now) {
			locations = append(locations, item.value)
		}
	}
	return locations
}

func (s *ProcessingState) SetTrackableLocation(key string, value gen.Location, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latestTrackableLocation[key] = expiringLocation{value: value, expiresAt: s.nowUTC().Add(ttl)}
}

func (s *ProcessingState) GetTrackableLocation(key string) (gen.Location, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.latestTrackableLocation[key]
	if !ok || !item.expiresAt.After(s.nowUTC()) {
		delete(s.latestTrackableLocation, key)
		return gen.Location{}, false
	}
	return item.value, true
}

func (s *ProcessingState) DeleteTrackableLocation(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.latestTrackableLocation, key)
}

func (s *ProcessingState) ListTrackableLocations() []gen.Location {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	locations := make([]gen.Location, 0, len(s.latestTrackableLocation))
	for key, item := range s.latestTrackableLocation {
		if !item.expiresAt.After(now) {
			delete(s.latestTrackableLocation, key)
			continue
		}
		locations = append(locations, item.value)
	}
	return locations
}

func (s *ProcessingState) GetProximityState(key string) (proximityResolutionState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.proximity[key]
	if !ok || !item.expiresAt.After(s.nowUTC()) {
		delete(s.proximity, key)
		return proximityResolutionState{}, false
	}
	return item.value, true
}

func (s *ProcessingState) SetProximityState(key string, value proximityResolutionState, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proximity[key] = expiringProximityState{value: value, expiresAt: s.nowUTC().Add(ttl)}
}

func (s *ProcessingState) DeleteProximityState(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.proximity, key)
}

func (s *ProcessingState) IsInsideFence(trackableID, fenceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.fenceMembership[trackableID]
	if !ok {
		return false
	}
	membership, ok := current[fenceID]
	if !ok || (!membership.expiresAt.IsZero() && !membership.expiresAt.After(s.nowUTC())) {
		delete(current, fenceID)
		if len(current) == 0 {
			delete(s.fenceMembership, trackableID)
		}
		return false
	}
	return true
}

func (s *ProcessingState) ListInsideFences(trackableID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.fenceMembership[trackableID]
	if !ok {
		return nil
	}
	now := s.nowUTC()
	ids := make([]string, 0, len(current))
	for fenceID, membership := range current {
		if !membership.expiresAt.IsZero() && !membership.expiresAt.After(now) {
			delete(current, fenceID)
			continue
		}
		ids = append(ids, fenceID)
	}
	if len(current) == 0 {
		delete(s.fenceMembership, trackableID)
	}
	return ids
}

func (s *ProcessingState) SetInsideFence(trackableID, fenceID string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.fenceMembership[trackableID]
	if current == nil {
		current = map[string]expiringFenceMembership{}
		s.fenceMembership[trackableID] = current
	}
	current[fenceID] = expiringFenceMembership{expiresAt: s.nowUTC().Add(ttl)}
}

func (s *ProcessingState) FenceMembershipState(trackableID, fenceID string) (expiringFenceMembership, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.fenceMembership[trackableID]
	if !ok {
		return expiringFenceMembership{}, false
	}
	membership, ok := current[fenceID]
	if !ok || (!membership.expiresAt.IsZero() && !membership.expiresAt.After(s.nowUTC())) {
		delete(current, fenceID)
		if len(current) == 0 {
			delete(s.fenceMembership, trackableID)
		}
		return expiringFenceMembership{}, false
	}
	return membership, true
}

func (s *ProcessingState) UpdateFenceMembershipState(trackableID, fenceID string, ttl time.Duration, update func(*expiringFenceMembership)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.fenceMembership[trackableID]
	if current == nil {
		current = map[string]expiringFenceMembership{}
		s.fenceMembership[trackableID] = current
	}
	membership := current[fenceID]
	membership.expiresAt = s.nowUTC().Add(ttl)
	update(&membership)
	current[fenceID] = membership
}

func (s *ProcessingState) ClearInsideFence(trackableID, fenceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.fenceMembership[trackableID]
	if current == nil {
		return
	}
	delete(current, fenceID)
	if len(current) == 0 {
		delete(s.fenceMembership, trackableID)
	}
}

func (s *ProcessingState) SetMotion(trackableID string, value gen.TrackableMotion, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.motions[trackableID] = expiringMotion{value: value, expiresAt: s.nowUTC().Add(ttl)}
}

func (s *ProcessingState) GetMotion(trackableID string) (gen.TrackableMotion, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.motions[trackableID]
	if !ok || !item.expiresAt.After(s.nowUTC()) {
		delete(s.motions, trackableID)
		return gen.TrackableMotion{}, false
	}
	return item.value, true
}

func (s *ProcessingState) DeleteMotion(trackableID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.motions, trackableID)
}

func (s *ProcessingState) ListActiveMotions() []gen.TrackableMotion {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	motions := make([]gen.TrackableMotion, 0, len(s.motions))
	for key, item := range s.motions {
		if !item.expiresAt.After(now) {
			delete(s.motions, key)
			continue
		}
		motions = append(motions, item.value)
	}
	return motions
}

func (s *ProcessingState) setCollisionMotion(motion gen.TrackableMotion, point [2]float64, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.collisionMotions[motion.Id] = expiringMotion{value: motion, expiresAt: s.nowUTC().Add(ttl)}
	if entry, ok := newIndexedCollisionMotion(motion, point); ok {
		s.collisionIndex.add(entry)
	} else {
		s.collisionIndex.remove(motion.Id)
	}
}

func (s *ProcessingState) closestCollisionMotions(location gen.Location, point [2]float64, radius float64) []gen.TrackableMotion {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.nowUTC()
	nearby := s.collisionIndex.Nearby(location, point, radius)
	out := make([]gen.TrackableMotion, 0, len(nearby))
	for _, entry := range nearby {
		if item := s.collisionMotions[entry.motion.Id]; item.expiresAt.After(now) {
			out = append(out, item.value)
		}
	}
	return out
}

func (s *ProcessingState) getCollisionMotion(id string) (gen.TrackableMotion, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item := s.collisionMotions[id]
	return item.value, item.expiresAt.After(s.nowUTC())
}

func (s *ProcessingState) deleteCollisionMotion(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCollisionMotionLocked(id)
}

func (s *ProcessingState) deleteCollisionMotionLocked(id string) {
	delete(s.collisionMotions, id)
	s.collisionIndex.remove(id)
}

func (s *ProcessingState) GetCollisionState(key string) (activeCollisionState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.collisions[key]
	if !ok || (!item.expiresAt.IsZero() && !item.expiresAt.After(s.nowUTC())) {
		s.deleteCollisionStateLocked(key)
		return activeCollisionState{}, false
	}
	return item.value, true
}

func (s *ProcessingState) SetCollisionState(key string, value activeCollisionState, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var expires time.Time
	if ttl > 0 {
		expires = s.nowUTC().Add(ttl)
	}
	s.collisions[key] = expiringCollisionState{value: value, expiresAt: expires}
	for _, id := range []string{value.leftMotion.Id, value.rightMotion.Id} {
		if s.collisionPairs[id] == nil {
			s.collisionPairs[id] = map[string]struct{}{}
		}
		s.collisionPairs[id][key] = struct{}{}
	}
}

func (s *ProcessingState) DeleteCollisionState(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCollisionStateLocked(key)
}
func (s *ProcessingState) deleteCollisionStateLocked(key string) {
	item, ok := s.collisions[key]
	if !ok {
		return
	}
	for _, id := range []string{item.value.leftMotion.Id, item.value.rightMotion.Id} {
		delete(s.collisionPairs[id], key)
		if len(s.collisionPairs[id]) == 0 {
			delete(s.collisionPairs, id)
		}
	}
	delete(s.collisions, key)
}
func (s *ProcessingState) collisionsForTrackable(id string) []activeCollisionState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]activeCollisionState, 0, len(s.collisionPairs[id]))
	for key := range s.collisionPairs[id] {
		out = append(out, s.collisions[key].value)
	}
	return out
}

func (s *ProcessingState) GetKalmanTrackState(trackableID string) (kalmanTrackState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.kalmanTracks[trackableID]
	if !ok || !item.expiresAt.After(s.nowUTC()) {
		delete(s.kalmanTracks, trackableID)
		return kalmanTrackState{}, false
	}
	return item.value, true
}

func (s *ProcessingState) SetKalmanTrackState(trackableID string, value kalmanTrackState, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kalmanTracks[trackableID] = expiringKalmanTrack{value: value, expiresAt: s.nowUTC().Add(ttl)}
}

func (s *ProcessingState) DeleteKalmanTrackState(trackableID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.kalmanTracks, trackableID)
}

// StartSweeper periodically removes expired entries from in-memory transient
// state so stale keys do not accumulate indefinitely.
func (s *ProcessingState) StartSweeper(ctx context.Context, interval time.Duration) {
	if s == nil {
		return
	}
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.SweepExpired()
			}
		}
	}()
}

// SweepExpired removes transient entries whose TTL has elapsed.
func (s *ProcessingState) SweepExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowUTC()
	for key, expiresAt := range s.dedup {
		if !expiresAt.After(now) {
			delete(s.dedup, key)
		}
	}
	for key, item := range s.latestLocations {
		if !item.expiresAt.After(now) {
			s.deleteLatestLocationLocked(key)
		}
	}
	for id, candidates := range s.trackableCandidates {
		for key, item := range candidates {
			if !item.expiresAt.After(now) {
				delete(candidates, key)
			}
		}
		if len(candidates) == 0 {
			delete(s.trackableCandidates, id)
		}
	}
	for id, item := range s.trackableInputs {
		if !item.expiresAt.After(now) {
			delete(s.trackableInputs, id)
		}
	}
	for key, item := range s.latestTrackableLocation {
		if !item.expiresAt.After(now) {
			delete(s.latestTrackableLocation, key)
		}
	}
	for key, item := range s.proximity {
		if !item.expiresAt.After(now) {
			delete(s.proximity, key)
		}
	}
	for trackableID, memberships := range s.fenceMembership {
		for fenceID, membership := range memberships {
			if !membership.expiresAt.IsZero() && !membership.expiresAt.After(now) {
				delete(memberships, fenceID)
			}
		}
		if len(memberships) == 0 {
			delete(s.fenceMembership, trackableID)
		}
	}
	for key, item := range s.motions {
		if !item.expiresAt.After(now) {
			delete(s.motions, key)
		}
	}
	for key, item := range s.collisionMotions {
		if !item.expiresAt.After(now) {
			s.deleteCollisionMotionLocked(key)
		}
	}
	for key, item := range s.collisions {
		if !item.expiresAt.IsZero() && !item.expiresAt.After(now) {
			s.deleteCollisionStateLocked(key)
		}
	}
	for key, item := range s.kalmanTracks {
		if !item.expiresAt.After(now) {
			delete(s.kalmanTracks, key)
		}
	}
}
