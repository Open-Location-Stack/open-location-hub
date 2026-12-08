package hub

import (
	"context"
	"net/http"

	"github.com/formation-res/open-location-hub/internal/auth"
	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

func trackableWorkspace(ctx context.Context) pgtype.Text {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return pgtype.Text{}
	}
	scope, _ := principal.Scope()
	workspaceID := scope.WorkspaceID()
	return pgtype.Text{String: workspaceID, Valid: workspaceID != ""}
}

func validateWorkspaceTrackableProviders(workspace pgtype.Text, providers *gen.StringIdList) error {
	ids := stringSliceValue(providers)
	if workspace.Valid && (len(ids) > 1 || (len(ids) == 1 && ids[0] != workspace.String)) {
		return &HTTPError{Status: http.StatusForbidden, Type: "authorization_failed", Message: "trackable assignments must use the caller's workspace provider"}
	}
	return nil
}

func (s *Service) workspaceMembershipFences(ctx context.Context, workspace pgtype.Text, fenceIDs []string) ([]gen.Fence, error) {
	ids := make([]pgtype.UUID, 0, len(fenceIDs))
	for _, value := range fenceIDs {
		id, err := uuid.Parse(value)
		if err == nil {
			ids = append(ids, uuidParam(id))
		}
	}
	fences := make([]gen.Fence, 0, len(ids))
	if len(ids) == 0 {
		return fences, nil
	}
	rows, err := s.queries.ListWorkspaceMembershipFences(ctx, sqlcgen.ListWorkspaceMembershipFencesParams{WorkspaceID: workspace, Ids: ids})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		fence, err := decodePayload[gen.Fence](row.Payload)
		if err != nil {
			return nil, err
		}
		fences = append(fences, fence)
	}
	return fences, nil
}
