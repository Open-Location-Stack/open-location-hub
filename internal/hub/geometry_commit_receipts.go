package hub

import (
	"context"
	"errors"
	"net/http"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const maxGeometryCommitReceipts = 64

type geometryWriteReceiptKey struct{}

// GeometryWriteReceipt records the exact configuration commit returned for a write.
type GeometryWriteReceipt struct {
	Revision      int64
	PayloadSha256 string
	Deleted       bool
}

// WithGeometryWriteReceipt requests an exact commit receipt for one synchronous geometry write.
func WithGeometryWriteReceipt(ctx context.Context) (context.Context, *GeometryWriteReceipt) {
	receipt := new(GeometryWriteReceipt)
	return context.WithValue(ctx, geometryWriteReceiptKey{}, receipt), receipt
}

type geometryTransactionRunner interface {
	InTransaction(context.Context, func(sqlcgen.Querier) error) error
}

func (s *Service) writeGeometryWithReceipt(ctx context.Context, kind string, id uuid.UUID, deleted bool, write func(sqlcgen.Querier) ([]byte, error)) error {
	receipt, requested := ctx.Value(geometryWriteReceiptKey{}).(*GeometryWriteReceipt)
	if !requested {
		_, err := write(s.queries)
		return err
	}
	scope := geometryScope(ctx)
	if !scope.CanReadGeometryRevisions() {
		return &HTTPError{Status: http.StatusForbidden, Type: "authorization_failed", Message: "geometry write receipts require a trusted workspace binding"}
	}
	runner, ok := s.queries.(geometryTransactionRunner)
	if !ok {
		return errors.New("geometry write receipts require transaction support")
	}
	var committed GeometryWriteReceipt
	err := runner.InTransaction(ctx, func(queries sqlcgen.Querier) error {
		payload, err := write(queries)
		if err != nil {
			return err
		}
		row, err := queries.GetWorkspaceGeometryWriteReceipt(ctx, sqlcgen.GetWorkspaceGeometryWriteReceiptParams{
			WorkspaceID: scope.WorkspaceID(), ResourceKind: kind, ResourceID: id.String(), Deleted: deleted, Payload: payload,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return &HTTPError{Status: http.StatusConflict, Type: "conflict", Message: "exact geometry write receipt is unavailable"}
		}
		if err != nil {
			return err
		}
		committed = GeometryWriteReceipt{Revision: row.GeometryRevision.Int64, PayloadSha256: row.GeometryPayloadSha256.String, Deleted: deleted}
		return nil
	})
	if err != nil {
		return err
	}
	*receipt = committed
	return nil
}

// GetGeometryConfigurationRevisions reads one snapshot of exact workspace geometry commit receipts.
func (s *Service) GetGeometryConfigurationRevisions(ctx context.Context, params gen.GetGeometryConfigurationRevisionsParams) ([]gen.GeometryConfigurationRevision, error) {
	scope := geometryScope(ctx)
	if !scope.CanReadGeometryRevisions() {
		return nil, &HTTPError{Status: http.StatusForbidden, Type: "authorization_failed", Message: "geometry commit readback requires a trusted workspace binding"}
	}
	var zoneIDs, fenceIDs []uuid.UUID
	if params.ZoneId != nil {
		zoneIDs = *params.ZoneId
	}
	if params.FenceId != nil {
		fenceIDs = *params.FenceId
	}
	total := len(zoneIDs) + len(fenceIDs)
	if total == 0 || total > maxGeometryCommitReceipts {
		return nil, badRequest("select between 1 and 64 zone or fence UUIDs")
	}
	zones := distinctGeometryIDs(zoneIDs)
	fences := distinctGeometryIDs(fenceIDs)
	if len(zones)+len(fences) != total {
		return nil, badRequest("duplicate geometry UUIDs in the same resource kind")
	}

	rows, err := s.queries.GetWorkspaceGeometryCommitReceipts(ctx, sqlcgen.GetWorkspaceGeometryCommitReceiptsParams{
		WorkspaceID: scope.WorkspaceID(), ZoneIds: zones, FenceIds: fences,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) != total {
		return nil, notFound("one or more requested geometry resources were not found")
	}
	out := make([]gen.GeometryConfigurationRevision, 0, len(rows))
	for _, row := range rows {
		id, err := uuid.Parse(row.ResourceID)
		if err != nil {
			return nil, errors.New("invalid UUID in geometry commit receipt")
		}
		entry := gen.GeometryConfigurationRevision{
			Id: id, ResourceKind: gen.GeometryConfigurationRevisionResourceKind(row.ResourceKind), State: gen.Unrecorded,
		}
		if row.GeometryRevision.Valid {
			entry.Revision = &row.GeometryRevision.Int64
			if row.GeometryDeleted.Bool {
				entry.State = gen.Deleted
			} else {
				entry.State = gen.Current
				entry.PayloadSha256 = &row.GeometryPayloadSha256.String
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

func distinctGeometryIDs(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		if _, exists := seen[id]; !exists {
			seen[id] = struct{}{}
			out = append(out, id.String())
		}
	}
	return out
}
