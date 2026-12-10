package retrieval

import (
	"context"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// PersonsCoverage is the optional Routing capability that settles, from what
// the writers stored, whether every Version of a generation was published with
// metadata.persons projected. PostgreSQL's ProjectionStore implements it.
type PersonsCoverage interface {
	PersonsComplete(ctx context.Context, org, generationID string) (bool, error)
}

// ProjectsFilter reports whether generation g answers a filter, facet or
// browse on the named fields without silently missing Versions. A generation
// built before metadata.persons was projected never does (its recorded
// capability). One that records the capability can still hold Versions a
// previous binary published during a rolling upgrade or a rebuild, so persons
// also needs the stored rows to vouch for every Version.
func (s Service) ProjectsFilter(ctx context.Context, org string, g content.Generation, fields []string) (bool, error) {
	if !g.ProjectsFilter(fields...) {
		return false, nil
	}
	if !slices.Contains(fields, corpus.PersonsField) {
		return true, nil
	}
	coverage, ok := s.Routing.(PersonsCoverage)
	if !ok {
		return false, nil
	}
	return coverage.PersonsComplete(ctx, org, g.ID)
}

// PersonsObjectCoverage checks the externally stored search objects. An old
// enrichment worker can replace a segment without updating catalog coverage.
type PersonsObjectCoverage interface {
	CheckPersonsObjects(context.Context, string, []Route) error
}

func (s Service) checkPersonsObjects(ctx context.Context, org string, routes []Route) error {
	if coverage, ok := s.Projection.(PersonsObjectCoverage); ok {
		if err := coverage.CheckPersonsObjects(ctx, org, routes); err != nil {
			return unavailable(err)
		}
	}
	return nil
}

func (p MetadataProjection) CheckPersonsObjects(ctx context.Context, org string, routes []Route) error {
	if coverage, ok := p.Projection.(PersonsObjectCoverage); ok {
		return coverage.CheckPersonsObjects(ctx, org, routes)
	}
	return nil
}
