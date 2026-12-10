package postgres

import (
	"context"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type projectionTxKey struct{}

type projectionTx struct {
	pool *pgxpool.Pool
	tx   pgx.Tx
}

// withProjectionTx binds tx to a projection call made while tx is open, so
// the projection reads generation state through it: rows tx wrote and has
// not committed included, and without a second pool connection.
func withProjectionTx(ctx context.Context, pool *pgxpool.Pool, tx pgx.Tx) context.Context {
	return context.WithValue(ctx, projectionTxKey{}, projectionTx{pool: pool, tx: tx})
}

// GenerationShardCount is the virtual sub-tenant count a generation records,
// content.Generation.ShardCount of its effective spaces: 1 for every
// generation built without a shard count. A generation that does not exist
// has no sub-tenants, so it reads as 1. The projection resolves lifecycle
// calls that name a generation only by id through it.
func (s ProjectionStore) GenerationShardCount(ctx context.Context, generationID string) (int, error) {
	var q querier = database(ctx, s.Pool)
	if bound, ok := ctx.Value(projectionTxKey{}).(projectionTx); ok && bound.pool == s.Pool {
		q = bound.tx
	}
	var raw []byte
	err := q.QueryRow(ctx, `SELECT g.spaces FROM `+effectiveGenerationsSQL+` g WHERE g.id=$1`, generationID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	spaces, err := scanSpaces(raw)
	if err != nil {
		return 0, err
	}
	return content.Generation{Spaces: spaces}.ShardCount(), nil
}
