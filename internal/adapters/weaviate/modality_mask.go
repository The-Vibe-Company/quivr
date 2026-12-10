package weaviate

import (
	"context"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"golang.org/x/sync/errgroup"
)

// ModalityResolver exposes the Store's authoritative Corpus modality resolver
// for round-level fencing.
func (s *Store) ModalityResolver() content.CorpusModalityResolver { return s.Modalities }

type routeModalityOmitKey struct{}

func withOmittedModalities(ctx context.Context, omitted map[string]uint8) context.Context {
	if len(omitted) == 0 {
		return ctx
	}
	return context.WithValue(ctx, routeModalityOmitKey{}, omitted)
}

// canOmitModalityFilter reports whether every route in routes was cleared to
// omit its redundant modality filter on this search attempt.
func canOmitModalityFilter(ctx context.Context, routes []retrieval.Route) bool {
	if len(routes) == 0 || retrieval.ForceModalityFilter(ctx) {
		return false
	}
	omitted, _ := ctx.Value(routeModalityOmitKey{}).(map[string]uint8)
	if len(omitted) == 0 {
		return false
	}
	for _, r := range routes {
		if _, ok := omitted[r.CorpusID]; !ok {
			return false
		}
	}
	return true
}

func (s *Store) resolveRouteModality(ctx context.Context, org, corpusID string, requestedMask uint8) (omit bool) {
	defer func() {
		if r := recover(); r != nil {
			logRecoveredPanic(ctx, "resolve_modality", r)
			omit = false
		}
	}()
	state, err := s.Modalities.CorpusModalities(ctx, org, corpusID)
	if err != nil || !state.Known {
		return false
	}
	return content.ModalityMaskCovers(requestedMask, state.Mask)
}

// resolveModalityOmission returns the subset of routes whose Corpus is known to
// contain only modalities covered by modalities, mapped to the requested
// modality bitmask that must remain a superset during the post-search fence.
// Unknown, mixed, unprojected, or errored Corpora are never included.
func (s *Store) resolveModalityOmission(ctx context.Context, routes []retrieval.Route, org string, modalities []string) map[string]uint8 {
	if s.Modalities == nil || len(routes) == 0 || len(modalities) == 0 || retrieval.ForceModalityFilter(ctx) {
		return nil
	}
	requestedMask, ok := content.ModalityMaskFromStrings(modalities)
	if !ok {
		return nil
	}
	if len(routes) == 1 {
		r := routes[0]
		if !r.Generation.ModalityProjected {
			return nil
		}
		if s.resolveRouteModality(ctx, org, r.CorpusID, requestedMask) {
			return map[string]uint8{r.CorpusID: requestedMask}
		}
		return nil
	}
	eligible := make([]bool, len(routes))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(maxVisibilityConcurrency)
	for i, route := range routes {
		if !route.Generation.ModalityProjected {
			continue
		}
		idx, cid := i, route.CorpusID
		group.Go(func() error {
			if gctx.Err() != nil {
				return nil
			}
			eligible[idx] = s.resolveRouteModality(gctx, org, cid, requestedMask)
			return nil
		})
	}
	_ = group.Wait()

	var omitted map[string]uint8
	for i, route := range routes {
		if !eligible[i] {
			continue
		}
		if omitted == nil {
			omitted = make(map[string]uint8, len(routes))
		}
		omitted[route.CorpusID] = requestedMask
	}
	return omitted
}

func (s *Store) checkModalityCurrent(ctx context.Context, org string, expected map[string]uint8) (current bool, err error) {
	if len(expected) == 0 {
		return true, nil
	}
	defer func() {
		if r := recover(); r != nil {
			logRecoveredPanic(ctx, "modality_current", r)
			current, err = false, retrieval.ErrUnavailable
		}
	}()
	return s.Modalities.CorpusModalitiesCurrent(ctx, org, expected)
}

// searchUnrestricted runs a non-visibility-enforced search, omitting redundant
// modality filters on known single-modality routes and fencing them against
// concurrent ingestion of a second modality.
func (s *Store) searchUnrestricted(ctx context.Context, routes []retrieval.Route, scope corpus.Scope, q retrieval.Request) ([]content.Candidate, error) {
	if s.Modalities == nil || len(q.Modalities) == 0 || q.EvaluationPlugin != "" || retrieval.ForceModalityFilter(ctx) {
		return s.searchRouted(ctx, routes, scope, q)
	}
	omitted := s.resolveModalityOmission(ctx, routes, scope.Organization, q.Modalities)
	if len(omitted) == 0 {
		return s.searchRouted(ctx, routes, scope, q)
	}
	rows, err := s.searchRouted(withOmittedModalities(ctx, omitted), routes, scope, q)
	if err != nil {
		return nil, err
	}
	if retrieval.DeferRoundModality(ctx, s, scope.Organization, omitted) {
		return rows, nil
	}
	current, fenceErr := s.checkModalityCurrent(ctx, scope.Organization, omitted)
	if fenceErr == nil && current {
		return rows, nil
	}
	// A new modality may have been ingested while the index ranked, or the
	// fence check failed. Discard unfiltered candidates and retry with the
	// explicit modality filter enforced.
	return s.searchRouted(retrieval.WithForceModalityFilter(ctx), routes, scope, q)
}

// fenceVisibilityAndModality runs the visibility revision check and, when any
// route omitted its modality filter, the canonical modality fence in parallel.
func (s *Store) fenceVisibilityAndModality(ctx context.Context, org string, revisions map[string]int64, omitted map[string]uint8) (visCurrent bool, visErr error, modCurrent bool, modErr error) {
	if len(omitted) == 0 {
		visCurrent, visErr = s.Visibility.Current(ctx, org, revisions)
		return visCurrent, visErr, true, nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		modCurrent, modErr = s.checkModalityCurrent(ctx, org, omitted)
	}()
	visCurrent, visErr = s.Visibility.Current(ctx, org, revisions)
	wg.Wait()
	return visCurrent, visErr, modCurrent, modErr
}

func (s *Store) observeDocumentModalities(g content.Generation, org, corpusID string, v content.Version, seg content.Segmentation) {
	if !g.ModalityProjected || s.Modalities == nil {
		return
	}
	observer, ok := s.Modalities.(content.CorpusModalityObserver)
	if !ok {
		return
	}
	if mask := content.SegmentationModalityMask(seg, v.HasAudioPart()); mask != 0 {
		observer.ObserveCorpusModalities(org, corpusID, mask)
	}
}

func (s *Store) observeBatchModalities(g content.Generation, org, corpusID string, docs []retrieval.DocumentProjection) {
	if !g.ModalityProjected || s.Modalities == nil {
		return
	}
	observer, ok := s.Modalities.(content.CorpusModalityObserver)
	if !ok {
		return
	}
	var mask uint8
	for _, d := range docs {
		mask |= content.SegmentationModalityMask(d.Segmentation, d.Version.HasAudioPart())
	}
	if mask != 0 {
		observer.ObserveCorpusModalities(org, corpusID, mask)
	}
}
