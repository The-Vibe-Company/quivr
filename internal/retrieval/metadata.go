package retrieval

import (
	"context"
	"errors"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// MetadataProjection publishes search and catalog projections from the same
// pinned mapping. A retry can repeat either write before coverage is committed.
type MetadataProjection struct {
	Projection
	Metadata content.MetadataWriter
}

func (p MetadataProjection) Publish(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	publishCtx, coverage := observePersonsReplay(ctx, g)
	if err := p.Projection.Publish(publishCtx, g, org, corpusID, namespace, v, seg); err != nil {
		return err
	}
	if !g.MetadataProjected {
		return nil
	}
	return p.Metadata.SaveProjectionMetadata(ctx, org, v.ID, g.ID, content.CatalogMetadata(v, g, coverage.complete(v.ID)))
}

// VersionMetadata is the catalog metadata of one Version in a generation.
type VersionMetadata struct {
	VersionID string
	Values    map[string]any
}

// BatchMetadataWriter is an optional content.MetadataWriter capability that
// saves the catalog metadata of several Versions of one generation together.
// Its result equals SaveProjectionMetadata for each Version, in order.
type BatchMetadataWriter interface {
	SaveProjectionMetadataBatch(ctx context.Context, org, generationID string, items []VersionMetadata) error
}

// saveMetadata records the catalog metadata of published documents, through
// the writer's batch capability when it has one.
func (p MetadataProjection) saveMetadata(ctx context.Context, g content.Generation, org string, docs []DocumentProjection, coverage *personsReplay) error {
	if !g.MetadataProjected || len(docs) == 0 {
		return nil
	}
	if batch, ok := p.Metadata.(BatchMetadataWriter); ok {
		items := make([]VersionMetadata, len(docs))
		for i, d := range docs {
			items[i] = VersionMetadata{VersionID: d.Version.ID, Values: content.CatalogMetadata(d.Version, g, coverage.complete(d.Version.ID))}
		}
		return batch.SaveProjectionMetadataBatch(ctx, org, g.ID, items)
	}
	for _, d := range docs {
		if err := p.Metadata.SaveProjectionMetadata(ctx, org, d.Version.ID, g.ID, content.CatalogMetadata(d.Version, g, coverage.complete(d.Version.ID))); err != nil {
			return err
		}
	}
	return nil
}

// deferMetadata splits a batched MetadataProjection publication in two: the
// returned projection publishes only the search objects, and the returned
// function records the documents' catalog metadata. The caller must run it
// only after that publication succeeded, before coverage commits. Any other
// projection is returned unchanged with a nil function.
func deferMetadata(ctx context.Context, p Projection, g content.Generation, org string, docs []DocumentProjection) (context.Context, Projection, func(context.Context) error) {
	mp, ok := p.(MetadataProjection)
	if !ok {
		return ctx, p, nil
	}
	if _, batched := mp.Projection.(UnifiedBatchProjection); !batched {
		// The per-document path records metadata after each document.
		return ctx, p, nil
	}
	ctx, coverage := observePersonsReplay(ctx, g)
	return ctx, mp.Projection, func(ctx context.Context) error { return mp.saveMetadata(ctx, g, org, docs, coverage) }
}

type personsReplayKey struct{}

// WithIncompletePersons records versions whose immutable search objects lack
// expected persons values. A publisher that combines calls must forward the
// notification to the callers that own the affected version.
func WithIncompletePersons(ctx context.Context, report func(string)) context.Context {
	return context.WithValue(ctx, personsReplayKey{}, report)
}

// IncompletePersonsReporter returns the publication's replay notification.
func IncompletePersonsReporter(ctx context.Context) func(string) {
	report, _ := ctx.Value(personsReplayKey{}).(func(string))
	return report
}

type personsReplay struct {
	mu         sync.Mutex
	incomplete map[string]bool
}

func observePersonsReplay(ctx context.Context, g content.Generation) (context.Context, *personsReplay) {
	if !g.MetadataProjected || !g.PersonsProjected {
		return ctx, nil
	}
	replay := &personsReplay{incomplete: make(map[string]bool)}
	return WithIncompletePersons(ctx, func(version string) {
		replay.mu.Lock()
		defer replay.mu.Unlock()
		replay.incomplete[version] = true
	}), replay
}

func (r *personsReplay) complete(version string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.incomplete[version]
}

func (p MetadataProjection) UpdateLexicalText(ctx context.Context, g content.Generation, org, corpusID string, updates []content.SegmentLexicalUpdate) error {
	updater, ok := p.Projection.(LexicalProjection)
	if !ok {
		return errors.New("projection does not support lexical text updates")
	}
	return updater.UpdateLexicalText(ctx, g, org, corpusID, updates)
}

func (p MetadataProjection) ReadLeadPassages(ctx context.Context, routes []Route, org string, leads []content.LeadPassage) (map[int]string, error) {
	reader, ok := p.Projection.(LeadPassageProjection)
	if !ok {
		return nil, nil
	}
	return reader.ReadLeadPassages(ctx, routes, org, leads)
}

func (p MetadataProjection) UsesRouteRankFusion(routes []Route) bool {
	fusion, ok := p.Projection.(RouteRankFusion)
	return ok && fusion.UsesRouteRankFusion(routes)
}

func (p MetadataProjection) AcceptsPendingVector() bool {
	pending, ok := p.Projection.(PendingVectorProjection)
	return ok && pending.AcceptsPendingVector()
}

func (p MetadataProjection) ModalityResolver() content.CorpusModalityResolver {
	if source, ok := p.Projection.(ModalityProjection); ok {
		return source.ModalityResolver()
	}
	return nil
}
