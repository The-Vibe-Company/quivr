package postgres

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// PersonsComplete reports whether the stored catalog rows vouch for
// metadata.persons. Previous writers omit the marker. Current writers also
// omit it when a retry finds immutable search objects without expected
// person values. The partial index holds only rows missing the marker.
func (s ProjectionStore) PersonsComplete(ctx context.Context, org string, generationIDs []string) (bool, error) {
	return personsComplete(ctx, database(ctx, s.Pool), org, generationIDs)
}

func personsComplete(ctx context.Context, db querier, org string, generationIDs []string) (bool, error) {
	var complete bool
	err := db.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM projection_metadata
 WHERE organization=$1 AND generation_id=ANY($2::text[]) AND NOT (data @> `+personsMarkerSQL+`))`, org, generationIDs).Scan(&complete)
	return complete, err
}

// requireCatalogPersons checks readiness in the same database snapshot as the
// metadata read. An older writer can change coverage after HTTP routing.
func requireCatalogPersons(ctx context.Context, db querier, org string, routes []content.CatalogFilterRoute) error {
	generations := make([]string, 0, len(routes))
	for _, route := range routes {
		generations = append(generations, route.GenerationID)
	}
	complete, err := personsComplete(ctx, db, org, generations)
	if err != nil {
		return err
	}
	if !complete {
		return publicerr.MetadataFilterUnavailable
	}
	return nil
}

// personsMarkerSQL spells the marker exactly as the partial index predicate
// does, so the planner proves the predicate from the query.
const personsMarkerSQL = `'` + content.PersonsMarkerJSON + `'::jsonb`
