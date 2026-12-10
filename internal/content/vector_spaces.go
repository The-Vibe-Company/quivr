package content

import (
	"context"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// ErrCoverageDeferred reports that a Corpus holds more Records than an exact
// coverage count may visit. The count is not attempted: callers keep their
// last observation, or report coverage as unknown, and retry much later.
var ErrCoverageDeferred = errors.New("vector space coverage count deferred: corpus exceeds the scan limit")

type VectorSpaceStore interface {
	VectorSpaces(context.Context, string, string) (Generation, []SpaceCoverage, int64, error)
}

// VectorSpaces owns the permission and Corpus visibility of the space catalog.
type VectorSpaces struct {
	Store   VectorSpaceStore
	Corpora corpus.Store
}

func (s VectorSpaces) List(ctx context.Context, scope corpus.Scope, id string) (Generation, []SpaceCoverage, int64, error) {
	if err := scope.Require(corpus.ActionVectorSpacesRead); err != nil {
		return Generation{}, nil, 0, err
	}
	if s.Store == nil || !scope.Contains(id) {
		return Generation{}, nil, 0, corpus.ErrNotFound
	}
	if _, err := s.Corpora.Read(ctx, scope.Organization, id); err != nil {
		return Generation{}, nil, 0, err
	}
	return s.Store.VectorSpaces(ctx, scope.Organization, id)
}
