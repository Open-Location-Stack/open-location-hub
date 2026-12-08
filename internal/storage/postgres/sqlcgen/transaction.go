package sqlcgen

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// InTransaction runs a unit of work in an independent pool transaction and returns after commit.
func (q *Queries) InTransaction(ctx context.Context, work func(Querier) error) error {
	pool, ok := q.db.(*pgxpool.Pool)
	if !ok {
		return errors.New("an independent PostgreSQL transaction requires a pool")
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return work(q.WithTx(tx)) })
}
