package hub

import (
	"context"

	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
)

// CanReadWorkspaceZoneSource reports whether a bound workspace owns the zone
// selected by an exact UUID or source alias.
func (s *Service) CanReadWorkspaceZoneSource(ctx context.Context, reference string) bool {
	workspace := geometryWorkspaceID(ctx)
	if !workspace.Valid || reference == "" {
		return false
	}
	params := sqlcgen.ResolveWorkspaceZoneIDParams{WorkspaceID: workspace, Reference: textParam(&reference)}
	if id, err := uuid.Parse(reference); err == nil {
		params.ZoneID = uuidParam(id)
	}
	_, err := s.queries.ResolveWorkspaceZoneID(ctx, params)
	return err == nil
}
