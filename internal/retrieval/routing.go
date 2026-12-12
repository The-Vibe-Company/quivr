package retrieval

import (
	"context"
	"errors"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

// routingReads keeps authorization separate from the per-corpus errors and
// the optional Blob read. Authorization always takes precedence over both.
type routingReads struct {
	generations []content.Generation
	errs        []error
	queryBlob   content.VerifiedBlob
	authorized  bool
}

func (s Service) authorizeAndRoute(ctx context.Context, scope corpus.Scope, q Request) (routingReads, error) {
	var reads routingReads
	readQueryBlob := func(ctx context.Context) error {
		if q.QueryBlobID == "" {
			return nil
		}
		var err error
		reads.queryBlob, err = s.verifyQueryBlob(ctx, scope.Organization, q.QueryBlobID)
		return err
	}
	_, isBatch := s.Routing.(BatchRouting)
	if isBatch || s.RoutingCache.enabled() {
		route := func(ctx context.Context) error {
			var routeErr error
			reads.generations, reads.errs, routeErr = s.RoutingCache.route(ctx, s.Routing, scope, q.CorpusIDs)
			switch {
			case errors.Is(routeErr, corpus.ErrForbidden), errors.Is(routeErr, corpus.ErrArchived):
				return routeErr
			case routeErr != nil && !isBatch:
				// Separate stores return their authorization error as is.
				return routeErr
			case routeErr != nil:
				return unavailable(routeErr)
			case len(reads.generations) != len(q.CorpusIDs) || len(reads.errs) != len(q.CorpusIDs):
				return ErrUnavailable
			}
			reads.authorized = true
			return nil
		}
		if q.QueryBlobID == "" {
			err := guard(ctx, "routing.batch", func() error { return route(ctx) })
			return reads, err
		}
		// Verification reads an Organization-scoped descriptor. Authorization
		// still decides whether the descriptor or its error can be used.
		blobErrs, routeErr := readEachBeside(ctx, "routing.batch", route, 1, "routing.query_blob", func(ctx context.Context, _ int) error {
			return readQueryBlob(ctx)
		})
		if routeErr != nil {
			return reads, routeErr
		}
		return reads, blobErrs[0]
	}
	// Keep authorization and the query Blob ahead of route errors. Stores
	// with separate reads can overlap them while preserving request order.
	reads.generations = make([]content.Generation, len(q.CorpusIDs))
	var err error
	reads.errs, err = readEachBeside(ctx, "routing.authorize", func(ctx context.Context) error {
		if err := s.Routing.Authorize(ctx, scope, q.CorpusIDs); err != nil {
			return err
		}
		reads.authorized = true
		return readQueryBlob(ctx)
	}, len(q.CorpusIDs), "routing.generation", func(ctx context.Context, i int) (err error) {
		reads.generations[i], err = s.Routing.Generation(ctx, scope.Organization, q.CorpusIDs[i])
		return err
	})
	return reads, err
}

// selectRoutes checks generations in request order. On an error no route
// may be searched, but the catalog still has to answer for each generation
// that reached the person filter before the failure.
func (reads *routingReads) selectRoutes(q Request, started time.Time, out *Result) ([]Route, []string, error) {
	routes := make([]Route, 0, len(q.CorpusIDs))
	fields := corpus.FieldNames(q.Metadata)
	var persons []string
	if corpus.FiltersPersons(q.Metadata) {
		persons = make([]string, 0, len(q.CorpusIDs))
	}
	served := ""
	for i, id := range q.CorpusIDs {
		g, err := reads.generations[i], reads.errs[i]
		if err != nil {
			out.Usage = routingUsage(started)
			return nil, persons, unavailable(err)
		}
		if g.ProfileVersion != ProfileVersion {
			return nil, persons, ErrUnsupported
		}
		if len(q.RecordIDs) > 0 && !g.ItemKeywordsProjected {
			return nil, persons, ErrMetadataFilterUnavailable
		}
		if len(q.Metadata) > 0 {
			_, missing, resolveErr := corpus.ResolveFilters(q.Metadata, g.Fields)
			if resolveErr != nil {
				return nil, persons, resolveErr
			}
			if len(missing) > 0 {
				out.ExcludedCorpora = append(out.ExcludedCorpora, corpus.CorpusExclusion{CorpusID: id, Fields: missing})
				continue
			}
			if !g.ProjectsFilter(fields...) {
				return nil, persons, ErrMetadataFilterUnavailable
			}
			if persons != nil {
				persons = append(persons, g.ID)
			}
		}
		// Objects of an older generation carry no Source Namespace, so a
		// filter would silently drop them: refuse instead.
		if len(q.SourceNamespaces) > 0 && !g.SourceNamespaceProjected {
			return nil, persons, ErrSourceFilterUnavailable
		}
		// Likewise objects of a generation before modalities carry none.
		if len(q.Modalities) > 0 && !g.ModalityProjected {
			return nil, persons, ErrModalityFilterUnavailable
		}
		// One query ranks every Corpus in one space.
		if q.Mode == "semantic" && q.EvaluationPlugin == "" && served != "" && g.SpaceID != served {
			return nil, persons, ErrUnsupported
		}
		served = g.SpaceID
		routes = append(routes, Route{CorpusID: id, Generation: g})
	}
	return routes, persons, nil
}

func routingUsage(started time.Time) *Usage {
	elapsed := time.Since(started)
	return &Usage{Elapsed: elapsed, Phases: Phases{Routing: elapsed}}
}

// An all-excluded search still validates the query and reports its pinned profile.
func (s Service) noRoutes(q Request, started time.Time, out Result) (Result, error) {
	if _, err := normalizeQuery(q.Query); err != nil && q.QueryBlobID == "" {
		return out, ErrUnsupported
	}
	m := s.Ranker.Manifest()
	out.ProfileVersion = "plugin:" + m.ID + "@" + m.Version + "/" + q.Profile
	out.Usage = routingUsage(started)
	out.Usage.OverObjective = out.Usage.Elapsed > m.Contributions.Retrieval.Profiles[q.Profile].Objective()
	return out, nil
}
