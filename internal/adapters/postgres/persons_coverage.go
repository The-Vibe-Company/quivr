package postgres

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// PersonsComplete reports whether the stored catalog rows vouch for
// metadata.persons. Previous writers omit the marker. Current writers also
// omit it when a retry finds immutable search objects without expected
// person values. The partial index holds only rows missing the marker.
func (s ProjectionStore) PersonsComplete(ctx context.Context, org, generationID string) (bool, error) {
	var complete bool
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM projection_metadata
 WHERE organization=$1 AND generation_id=$2 AND NOT (data @> `+personsMarkerSQL+`))`, org, generationID).Scan(&complete)
	return complete, err
}

// personsMarkerSQL spells the marker exactly as the partial index predicate
// does, so the planner proves the predicate from the query.
const personsMarkerSQL = `'` + content.PersonsMarkerJSON + `'::jsonb`
