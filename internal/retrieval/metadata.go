package retrieval

import (
	"context"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// MetadataProjection publishes search and catalog projections from the same
// pinned mapping. A retry can repeat either write before coverage is committed.
type MetadataProjection struct {
	Projection
	Metadata content.MetadataWriter
}

func (p MetadataProjection) Publish(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	if err := p.Projection.Publish(ctx, g, org, corpusID, namespace, v, seg); err != nil {
		return err
	}
	if !g.MetadataProjected {
		return nil
	}
	return p.Metadata.SaveProjectionMetadata(ctx, org, v.ID, g.ID, content.ProjectionMetadata(v, g.Fields))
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
func (p MetadataProjection) saveMetadata(ctx context.Context, g content.Generation, org string, docs []DocumentProjection) error {
	if !g.MetadataProjected || len(docs) == 0 {
		return nil
	}
	if batch, ok := p.Metadata.(BatchMetadataWriter); ok {
		items := make([]VersionMetadata, len(docs))
		for i, d := range docs {
			items[i] = VersionMetadata{VersionID: d.Version.ID, Values: content.ProjectionMetadata(d.Version, g.Fields)}
		}
		return batch.SaveProjectionMetadataBatch(ctx, org, g.ID, items)
	}
	for _, d := range docs {
		if err := p.Metadata.SaveProjectionMetadata(ctx, org, d.Version.ID, g.ID, content.ProjectionMetadata(d.Version, g.Fields)); err != nil {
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
func deferMetadata(p Projection, g content.Generation, org string, docs []DocumentProjection) (Projection, func(context.Context) error) {
	mp, ok := p.(MetadataProjection)
	if !ok {
		return p, nil
	}
	if _, batched := mp.Projection.(UnifiedBatchProjection); !batched {
		// The per-document path records metadata after each document.
		return p, nil
	}
	return mp.Projection, func(ctx context.Context) error { return mp.saveMetadata(ctx, g, org, docs) }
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
