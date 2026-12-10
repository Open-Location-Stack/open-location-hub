package hub

import (
	"context"
	"errors"
	"net/http"

	"github.com/formation-res/open-location-hub/internal/httpapi/gen"
	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const maxGeometryCommitReceipts = 64

type geometryWriteReceiptKey struct{}

type geometryWriteRequest struct {
	receipt              *GeometryWriteReceipt
	expectedForeignID    string
	sourceRevisionSha256 string
}

// GeometryWriteReceipt records the exact configuration commit returned for a write.
type GeometryWriteReceipt struct {
	Revision      int64
	PayloadSha256 string
	Deleted       bool
}

// WithGeometryWriteReceipt requests a commit receipt for the supplied source and revision, when given.
func WithGeometryWriteReceipt(ctx context.Context, expectedForeignID, sourceRevisionSha256 string) (context.Context, *GeometryWriteReceipt) {
	receipt := new(GeometryWriteReceipt)
	request := geometryWriteRequest{receipt: receipt, expectedForeignID: expectedForeignID, sourceRevisionSha256: sourceRevisionSha256}
	return context.WithValue(ctx, geometryWriteReceiptKey{}, request), receipt
}

func expectedGeometryForeignID(ctx context.Context) pgtype.Text {
	request, _ := ctx.Value(geometryWriteReceiptKey{}).(geometryWriteRequest)
	return pgtype.Text{String: request.expectedForeignID, Valid: request.expectedForeignID != ""}
}

type geometryTransactionRunner interface {
	InTransaction(context.Context, func(sqlcgen.Querier) error) error
}

func (s *Service) writeGeometryWithReceipt(ctx context.Context, kind string, id uuid.UUID, deleted bool, write func(sqlcgen.Querier) ([]byte, error)) error {
	request, requested := ctx.Value(geometryWriteReceiptKey{}).(geometryWriteRequest)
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
		if request.expectedForeignID != "" && !deleted {
			if err := queries.EnableGeometryReceiptBootstrap(ctx); err != nil {
				return err
			}
		}
		if request.sourceRevisionSha256 != "" {
			if err := queries.SetGeometrySourceRevision(ctx, request.sourceRevisionSha256); err != nil {
				return err
			}
		}
		payload, err := write(queries)
		if errors.Is(err, pgx.ErrNoRows) && request.expectedForeignID != "" {
			// The attempted DML took the configuration head lock. Verify the
			// scoped row in a fresh statement before classifying a failed check.
			return geometrySourceMismatch(ctx, queries, kind, id)
		}
		if err != nil {
			return err
		}
		row, err := queries.GetWorkspaceGeometryWriteReceipt(ctx, sqlcgen.GetWorkspaceGeometryWriteReceiptParams{
			WorkspaceID: scope.WorkspaceID(), ResourceKind: kind, ResourceID: id.String(),
			Deleted: deleted, Payload: payload,
			ExpectedSourceRevision: pgtype.Text{String: request.sourceRevisionSha256, Valid: request.sourceRevisionSha256 != ""},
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
	*request.receipt = committed
	return nil
}

func geometrySourceMismatch(ctx context.Context, queries sqlcgen.Querier, kind string, id uuid.UUID) error {
	workspace := geometryWorkspaceID(ctx)
	var err error
	if kind == metadataTypeZone {
		_, err = queries.GetWorkspaceZone(ctx, sqlcgen.GetWorkspaceZoneParams{WorkspaceID: workspace, ID: uuidParam(id)})
	} else {
		_, err = queries.GetWorkspaceFence(ctx, sqlcgen.GetWorkspaceFenceParams{WorkspaceID: workspace, ID: uuidParam(id)})
	}
	if err != nil {
		return err
	}
	return &HTTPError{Status: http.StatusPreconditionFailed, Type: "precondition_failed", Message: "geometry source no longer matches the expected foreign ID"}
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
				if row.GeometryTombstoneForeignID.Valid {
					entry.SourceForeignId = &row.GeometryTombstoneForeignID.String
				}
			} else {
				entry.State = gen.Current
				entry.PayloadSha256 = &row.GeometryPayloadSha256.String
				if row.GeometrySourceRevisionSha256.Valid {
					entry.SourceRevisionSha256 = &row.GeometrySourceRevisionSha256.String
				}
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
