package hub

import (
	"context"

	"github.com/formation-res/open-location-hub/internal/auth"
)

func workspaceProviderID(ctx context.Context) (string, bool) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return "", false
	}
	scope, bound := principal.Scope()
	return scope.ProviderID(), bound && !scope.IsOperator()
}

func (s *Service) checkProviderLocationAccess(ctx context.Context, id string) error {
	if workspace, scoped := workspaceProviderID(ctx); scoped {
		if id != workspace {
			return notFound("provider not found")
		}
		exists, err := s.queries.WorkspaceProviderExists(ctx, workspace)
		if err != nil {
			return err
		}
		if exists {
			return nil
		}
	} else if _, ok := s.providerByID(ctx, id); ok {
		return nil
	}
	return notFound("provider not found")
}
