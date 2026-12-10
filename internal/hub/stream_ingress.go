package hub

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/ingest"
	"github.com/jackc/pgx/v5"
)

const maxObservationBatch = 1024

func boundIngressProvider(ctx context.Context) string {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return ""
	}
	scope, _ := principal.Scope()
	return scope.ProviderID()
}

func ingressProviderForbidden() *HTTPError {
	return &HTTPError{Status: http.StatusForbidden, Type: "authorization_failed", Message: "observation provider is outside the caller's scope"}
}

func (s *Service) validateWorkspaceObservationSources(ctx context.Context, locations []gen.Location) error {
	workspace := geometryWorkspaceID(ctx)
	if !workspace.Valid {
		return nil
	}
	for _, location := range locations {
		crs := locationCRS(location)
		if crs != "" && crs != "local" && location.ProviderType != "rfid" && location.ProviderType != "ibeacon" {
			continue
		}
		if _, err := s.resolveWorkspaceZoneID(ctx, workspace, location.Source); errors.Is(err, pgx.ErrNoRows) {
			return &HTTPError{Status: http.StatusForbidden, Type: "authorization_failed", Message: "observation source is outside the caller's workspace zones"}
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) validateExplicitTracks(ctx context.Context, locations []gen.Location) error {
	policy := s.cfg.ExplicitTrackableProviders
	boundProvider := boundIngressProvider(ctx)
	if len(policy) == 0 && boundProvider == "" {
		return nil
	}
	for _, location := range locations {
		if boundProvider == "" && !policy.Requires(location.ProviderId) {
			continue
		}
		if location.ProviderId != strings.TrimSpace(location.ProviderId) {
			return badRequest("provider ID must match its configured spelling")
		}
		id, explicit := ingest.ExplicitTrackableID(stringSliceValue(location.Trackables))
		if !explicit {
			return badRequest("provider requires exactly one explicit trackable UUID")
		}
		trackable, err := s.GetTrackable(ctx, id)
		if err != nil {
			var httpErr *HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != http.StatusNotFound {
				return err
			}
		}
		if !slices.Contains(stringSliceValue(trackable.LocationProviders), location.ProviderId) {
			return &HTTPError{Status: http.StatusForbidden, Type: "forbidden", Message: "trackable is not assigned to the provider"}
		}
	}
	return nil
}

// UsesDurableIngress reports whether observation acknowledgements follow Kafka commits.
func (s *Service) UsesDurableIngress() bool { return s.cfg.AppendObservations != nil }

func (s *Service) appendLocations(ctx context.Context, locations []gen.Location) error {
	batch := make([]ingest.Observation, 0, len(locations))
	for _, input := range locations {
		location := s.applyLocationDefaults(ctx, input)
		if err := validateLocation(location); err != nil {
			return err
		}
		if locationCRS(location) == "local" {
			if _, err := s.zoneForLocationSource(ctx, location); err != nil {
				return err
			}
		}
		location, err := s.resolveLocationTrackables(ctx, location)
		if err != nil {
			return err
		}
		batch = append(batch, ingest.Observation{
			Kind: ingest.Location, ProviderID: input.ProviderId, Source: input.Source,
			ObservedAt: input.TimestampGenerated, Payload: input, NormalizedLocation: location,
			ResolvedTrackableIDs: stringSliceValue(location.Trackables),
		})
	}
	return s.appendValidated(ctx, batch, "location")
}

func (s *Service) appendProximities(ctx context.Context, proximities []gen.Proximity) error {
	batch := make([]ingest.Observation, 0, len(proximities))
	for _, input := range proximities {
		if strings.TrimSpace(input.ProviderId) == "" || !validTechnology(input.ProviderType) || strings.TrimSpace(input.Source) == "" {
			return badRequest("proximity entries require provider_id, provider_type, and source")
		}
		zone, err := s.zoneForLocationSource(ctx, gen.Location{Source: input.Source})
		if err != nil {
			return err
		}
		candidate, err := resolveProximityCandidate(input, []gen.Zone{zone}, s.defaultProximityResolutionPolicy())
		if err != nil {
			return err
		}
		if minimum := candidate.Policy.EntryConfidenceMin; minimum > 0 {
			if confidence, ok := proximityConfidence(input.Properties); !ok || confidence < minimum {
				return badRequest("proximity confidence below configured minimum")
			}
		}
		resolved := input
		if resolved.TimestampGenerated == nil {
			now := s.now().UTC()
			resolved.TimestampGenerated = &now
		}
		location, err := s.resolveLocationTrackables(ctx, deriveLocationFromProximity(resolved, candidate.Zone, false))
		if err != nil {
			return err
		}
		batch = append(batch, ingest.Observation{
			Kind: ingest.Proximity, ProviderID: input.ProviderId, Source: input.Source,
			ObservedAt: input.TimestampGenerated, Payload: input, ResolvedProximityLocation: location,
			ResolvedTrackableIDs: stringSliceValue(location.Trackables),
		})
	}
	return s.appendValidated(ctx, batch, "proximity")
}

func (s *Service) appendValidated(ctx context.Context, batch []ingest.Observation, operation string) error {
	if err := s.cfg.AppendObservations(ctx, batch); err != nil {
		for range batch {
			s.telemetry().RecordIngestRecord(ctx, operation, "unconfirmed")
		}
		return &HTTPError{Status: http.StatusServiceUnavailable, Type: "ingest_unavailable",
			Message: "Durable acceptance is unconfirmed. Retry with the same observation payload."}
	}
	for range batch {
		s.telemetry().RecordIngestRecord(ctx, operation, "accepted")
	}
	return nil
}
