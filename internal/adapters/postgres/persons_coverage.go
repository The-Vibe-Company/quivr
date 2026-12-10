package postgres

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// PersonsComplete reports whether every Version whose catalog metadata a
// generation holds was published by a writer that projected metadata.persons:
// each such row carries content.PersonsMarkerJSON. A previous binary, running
// beside the new one during a rolling upgrade, publishes the same Version
// without the marker and without the persons its canonical metadata carries,
// into a generation whose recorded capability says otherwise. One such row is
// enough to answer false, so a persons filter, facet or browse is refused
// instead of silently missing that Version; a rebuild by capable workers
// restores it. A generation that holds no row has nothing to miss.
//
// The partial index projection_metadata_persons_pending holds only unmarked
// rows, so the probe reads at most one index entry once it exists.
func (s ProjectionStore) PersonsComplete(ctx context.Context, org, generationID string) (bool, error) {
	var complete bool
	err := database(ctx, s.Pool).QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM projection_metadata
 WHERE organization=$1 AND generation_id=$2 AND NOT (data @> `+personsMarkerSQL+`))`, org, generationID).Scan(&complete)
	return complete, err
}

// personsMarkerSQL spells the marker exactly as the partial index predicate
// does, so the planner proves the predicate from the query.
const personsMarkerSQL = `'` + content.PersonsMarkerJSON + `'::jsonb`
