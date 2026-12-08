package hub

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/formation-res/open-location-hub/internal/storage/postgres/sqlcgen"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestGeometryWriteReceiptUsesTransactionResult(t *testing.T) {
	scoped, _ := geometryTestPrincipals(t)
	id := uuid.New()
	payload := []byte("{\"radius\": 3.00}")
	commitFailure := errors.New("commit failed")
	digest := strings.Repeat("a", 64)
	sourceRevision := strings.Repeat("b", 64)
	for _, tt := range []struct {
		name               string
		readErr, commitErr error
		wantStatus         int
		wantRevision       int64
	}{
		{name: "committed", wantRevision: 17},
		{name: "receipt unavailable after write", readErr: pgx.ErrNoRows, wantStatus: http.StatusConflict},
		{name: "failed commit", commitErr: commitFailure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, receipt := WithGeometryWriteReceipt(scoped, "formation:workspace-a:source", sourceRevision)
			tx := &geometryWriteTestTx{read: func(arg sqlcgen.GetWorkspaceGeometryWriteReceiptParams) (sqlcgen.GetWorkspaceGeometryWriteReceiptRow, error) {
				if arg.WorkspaceID != "workspace-a" || arg.ResourceKind != "zone" || arg.ResourceID != id.String() ||
					arg.Deleted || string(arg.Payload) != string(payload) ||
					arg.ExpectedSourceRevision != (pgtype.Text{String: sourceRevision, Valid: true}) {
					t.Fatalf("receipt read did not use the normalized write result: %+v", arg)
				}
				return sqlcgen.GetWorkspaceGeometryWriteReceiptRow{
					GeometryRevision:      pgtype.Int8{Int64: 17, Valid: true},
					GeometryPayloadSha256: pgtype.Text{String: digest, Valid: true},
				}, tt.readErr
			}}
			s := Service{queries: &geometryWriteTestRunner{run: func(work func(sqlcgen.Querier) error) error {
				err := work(tx)
				if *receipt != (GeometryWriteReceipt{}) {
					t.Fatalf("receipt was published before commit: %+v", receipt)
				}
				if err != nil {
					return err
				}
				return tt.commitErr
			}}}
			err := s.writeGeometryWithReceipt(ctx, "zone", id, false, func(queries sqlcgen.Querier) ([]byte, error) {
				if queries != tx || !tx.bootstrap || tx.sourceRevision != sourceRevision {
					t.Fatal("write did not run with its transaction-local bootstrap and source revision")
				}
				return payload, nil
			})
			if tt.wantStatus != 0 {
				requireGeometryStatus(t, err, tt.wantStatus)
			} else if !errors.Is(err, tt.commitErr) {
				t.Fatalf("write error = %v, want %v", err, tt.commitErr)
			}
			if receipt.Revision != tt.wantRevision || (tt.wantRevision != 0 && receipt.PayloadSha256 != digest) {
				t.Fatalf("receipt = %+v, want revision %d", receipt, tt.wantRevision)
			}
		})
	}
}

type geometryWriteTestTx struct {
	sqlcgen.Querier
	bootstrap      bool
	sourceRevision string
	read           func(sqlcgen.GetWorkspaceGeometryWriteReceiptParams) (sqlcgen.GetWorkspaceGeometryWriteReceiptRow, error)
}

func (tx *geometryWriteTestTx) EnableGeometryReceiptBootstrap(context.Context) error {
	tx.bootstrap = true
	return nil
}

func (tx *geometryWriteTestTx) SetGeometrySourceRevision(_ context.Context, digest string) error {
	tx.sourceRevision = digest
	return nil
}

func (tx *geometryWriteTestTx) GetWorkspaceGeometryWriteReceipt(_ context.Context, args sqlcgen.GetWorkspaceGeometryWriteReceiptParams) (sqlcgen.GetWorkspaceGeometryWriteReceiptRow, error) {
	return tx.read(args)
}

type geometryWriteTestRunner struct {
	sqlcgen.Querier
	run func(func(sqlcgen.Querier) error) error
}

func (r *geometryWriteTestRunner) InTransaction(_ context.Context, work func(sqlcgen.Querier) error) error {
	return r.run(work)
}
