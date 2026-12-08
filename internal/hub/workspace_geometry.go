package hub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func geometryScope(ctx context.Context) auth.Scope {
	if principal, ok := auth.PrincipalFromContext(ctx); ok {
		scope, _ := principal.Scope()
		return scope
	}
	return auth.Scope{}
}

func geometryWorkspaceID(ctx context.Context) pgtype.Text {
	id := geometryScope(ctx).WorkspaceID()
	return pgtype.Text{String: id, Valid: id != ""}
}

// CanReadWorkspaceZoneSource reports whether the caller's workspace owns the
// zone selected by a UUID or exact source alias.
func (s *Service) CanReadWorkspaceZoneSource(ctx context.Context, reference string) bool {
	workspace := geometryWorkspaceID(ctx)
	if !workspace.Valid || reference == "" {
		return false
	}
	_, err := s.resolveWorkspaceZoneID(ctx, workspace, reference)
	return err == nil
}

func (s *Service) canonicalWorkspaceFenceZone(ctx context.Context, workspace pgtype.Text, fence gen.Fence, payload []byte) ([]byte, error) {
	if !workspace.Valid {
		return payload, nil
	}
	reference := fence.ZoneId
	if reference == nil {
		if strings.TrimSpace(stringPtrValue(fence.Crs)) == "local" {
			return nil, badRequest("zone_id is required for local fences")
		}
		return payload, nil
	}
	if strings.TrimSpace(*reference) == "" {
		return nil, badRequest("zone_id must identify a zone in the workspace")
	}
	resolved, err := s.resolveWorkspaceZoneID(ctx, workspace, *reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound("zone not found")
	}
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(payload, &doc); err != nil {
		return nil, err
	}
	doc["zone_id"] = json.RawMessage(strconv.Quote(uuid.UUID(resolved.Bytes).String()))
	return json.Marshal(doc)
}

func (s *Service) resolveWorkspaceZoneID(ctx context.Context, workspace pgtype.Text, reference string) (pgtype.UUID, error) {
	params := sqlcgen.ResolveWorkspaceZoneIDParams{WorkspaceID: workspace, Reference: textParam(&reference)}
	if zoneID, err := uuid.Parse(reference); err == nil {
		params.ZoneID = uuidParam(zoneID)
	}
	return s.queries.ResolveWorkspaceZoneID(ctx, params)
}

func geometryWriteError(workspace pgtype.Text, err error) error {
	var pgErr *pgconn.PgError
	if workspace.Valid && errors.As(err, &pgErr) {
		if pgErr.Code == "23503" {
			switch pgErr.ConstraintName {
			case "zones_workspace_id_fkey", "fences_workspace_id_fkey":
				return &HTTPError{Status: http.StatusConflict, Type: "conflict", Message: "workspace provider must exist before creating geometry"}
			case "fences_owned_zone":
				return &HTTPError{Status: http.StatusConflict, Type: "conflict", Message: "fence zone reference conflicts with the requested change"}
			}
		}
		if pgErr.Code == "23514" {
			return &HTTPError{Status: http.StatusConflict, Type: "conflict", Message: "geometry identity or zone reference conflicts with the requested change"}
		}
	}
	return translateDBError(err)
}
