package retrieval

import "context"

// PersonsCoverage checks whether every Version in the selected generations
// was published with metadata.persons projected.
type PersonsCoverage interface {
	PersonsComplete(ctx context.Context, org string, generationIDs []string) (bool, error)
}

// PersonsComplete checks all included generations in one snapshot. The
// generation flag alone cannot rule out an older writer during a rollout.
func (s Service) PersonsComplete(ctx context.Context, org string, generationIDs []string) (bool, error) {
	coverage, ok := s.Routing.(PersonsCoverage)
	if !ok {
		return false, nil
	}
	return coverage.PersonsComplete(ctx, org, generationIDs)
}

// PersonsObjectCoverage checks the externally stored search objects. An old
// enrichment worker can replace a segment without updating catalog coverage.
type PersonsObjectCoverage interface {
	CheckPersonsObjects(context.Context, string, []Route) error
}

// Both the catalog and external objects must be complete before and after
// ranking. Neither answer may be reused across the two reads.
func (s Service) checkPersons(ctx context.Context, org string, generations []string, routes []Route) error {
	complete, err := s.PersonsComplete(ctx, org, generations)
	if err != nil {
		return unavailable(err)
	}
	if !complete {
		return ErrMetadataFilterUnavailable
	}
	// A failed route selection checks only the preceding catalog entries.
	// The external index must never be consulted for a partial selection.
	if len(routes) == 0 {
		return nil
	}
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
