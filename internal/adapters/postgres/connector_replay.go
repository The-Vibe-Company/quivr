package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/jackc/pgx/v5"
)

var _ connectors.ReplayStore = ConnectorStore{}

// ReserveReplay serializes short reservations on the instance row so a
// multi-key replay reserves nothing and replicas agree on one winner.
func (s ConnectorStore) ReserveReplay(ctx context.Context, org, id, token string, keys []string, now, expires time.Time) (bool, error) {
	if len(keys) == 0 || len(keys) > 2 || token == "" || !expires.After(now) {
		return false, errors.New("invalid replay reservation")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var enabled bool
	err = tx.QueryRow(ctx, `SELECT enabled FROM connector_instances WHERE organization=$1 AND id=$2 FOR UPDATE`, org, id).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !enabled {
		return false, corpus.ErrNotFound
	}
	if err != nil {
		return false, err
	}
	// One statement prunes, checks every key against the live reservations,
	// and inserts the whole key set. The instance row is already locked, so the
	// statement's fresh snapshot sees the previous winner. A key that survives
	// the prune (expires_at>now) blocks the entire reservation; an expired row
	// for a requested key is replaced in place instead of colliding with the
	// DELETE that runs under the same snapshot.
	var duplicate bool
	var inserted int64
	if err = tx.QueryRow(ctx, `WITH expired AS (
 DELETE FROM connector_signature_replays WHERE organization=$1 AND connector_id=$2 AND expires_at<=$4 AND NOT (fingerprint=ANY($5::text[]))
), blocked AS MATERIALIZED (
 SELECT EXISTS(SELECT 1 FROM connector_signature_replays WHERE organization=$1 AND connector_id=$2 AND fingerprint=ANY($5::text[]) AND expires_at>$4) AS duplicate
), inserted AS (
 INSERT INTO connector_signature_replays AS r(organization,connector_id,fingerprint,reservation,expires_at)
 SELECT $1,$2,key,$3,$6 FROM unnest($5::text[]) AS key
 WHERE NOT (SELECT duplicate FROM blocked)
 ON CONFLICT (organization,connector_id,fingerprint) DO UPDATE SET reservation=excluded.reservation,expires_at=excluded.expires_at WHERE r.expires_at<=$4
 RETURNING 1
)
SELECT (SELECT duplicate FROM blocked),(SELECT count(*) FROM inserted)`, org, id, token, now, keys, expires).Scan(&duplicate, &inserted); err != nil {
		return false, err
	}
	if duplicate || inserted != int64(len(keys)) {
		return false, tx.Commit(ctx)
	}
	return true, tx.Commit(ctx)
}

// ReleaseReplay cannot erase a replacement reservation after expiry.
func (s ConnectorStore) ReleaseReplay(ctx context.Context, org, id, token string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM connector_signature_replays WHERE organization=$1 AND connector_id=$2 AND reservation=$3`, org, id, token)
	return err
}
