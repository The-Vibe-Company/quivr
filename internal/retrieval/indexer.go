package retrieval

import (
	"context"
	"errors"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/processing"
)

// Indexer publishes projections for the current route. It needs no query
// encoder, ranking plugin, authorization cache or candidate reader.
type Indexer struct {
	Routing    processing.GenerationRouter
	Projection content.ProjectionWriter
	Content    IndexContent
}

// IndexContent owns the canonical checks and commits around publication.
type IndexContent interface {
	processing.RecordReader
	Promote(context.Context, string, content.Segmentation, content.Generation) error
	EnrichmentEligible(ctx context.Context, org, versionID string) (bool, error)
	EnrichmentProgress(ctx context.Context, org, versionID, state, code string) error
	ReconcileServingEnrichment(context.Context, string, content.Segmentation, content.Generation) (bool, error)
	CommitEnrichment(context.Context, string, content.Segmentation, content.Generation, []content.EmbeddingData) error
}

// LexicalProjection is an optional Projection capability that updates only
// Segment.LexicalText on projected objects without modifying vectors or
// re-chunking the document.
type LexicalProjection interface {
	UpdateLexicalText(ctx context.Context, g content.Generation, org, corpusID string, updates []content.SegmentLexicalUpdate) error
}

func (s Indexer) Index(ctx context.Context, org string, v content.Version, seg content.Segmentation) error {
	return s.IndexWithEmbeddings(ctx, org, v, seg, content.Generation{}, nil)
}

// IndexWithEmbeddings publishes the final search objects when baseline
// derivation already persisted their vectors. Canonical promotion and the
// subsequent enrichment commit retain their existing responsibilities.
func (s Indexer) IndexWithEmbeddings(ctx context.Context, org string, v content.Version, seg content.Segmentation, derivedFor content.Generation, data []content.EmbeddingData) error {
	r, g, err := processing.VersionRoute(ctx, org, v, s.Content, s.Routing)
	if err != nil {
		return err
	}
	v.RecordACL = r.ACL
	if len(data) > 0 && g.ID == derivedFor.ID && g.ItemKeywordsProjected && content.CheckCoverage(seg, g, data) == nil {
		docs := []DocumentProjection{{Namespace: r.Source.Namespace, Version: v, Segmentation: seg, Embeddings: data}}
		err = PublishDocuments(ctx, s.Projection, g, org, r.Source.CorpusID, docs)
	} else {
		err = s.Projection.Publish(ctx, g, org, r.Source.CorpusID, r.Source.Namespace, v, seg)
	}
	if err != nil {
		return err
	}
	return s.Content.Promote(ctx, org, seg, g)
}

// PrepareIndex writes the external keyword projection before the canonical
// publication transaction. Readers still require canonical eligibility.
func (s Indexer) PrepareIndex(ctx context.Context, org string, v content.Version, seg content.Segmentation) (content.Generation, error) {
	r, g, err := processing.VersionRoute(ctx, org, v, s.Content, s.Routing)
	if err != nil {
		return g, err
	}
	return g, s.PrepareIndexRouted(ctx, org, v, seg, r, g)
}

// PrepareIndexRouted uses the canonical Record and generation resolved while
// selecting the ingestion owner. Canonical publication rechecks the route.
func (s Indexer) PrepareIndexRouted(ctx context.Context, org string, v content.Version, seg content.Segmentation, r content.Record, g content.Generation) error {
	v.RecordACL = r.ACL
	return s.Projection.Publish(ctx, g, org, r.Source.CorpusID, r.Source.Namespace, v, seg)
}

// IndexEmbeddings attaches a Version's vectors to its routed generation. A
// Version that is no longer current and eligible has nothing to serve, so its
// enrichment ends here instead of retrying against objects a rebuild never
// projected.
func (s Indexer) IndexEmbeddings(ctx context.Context, org string, v content.Version, seg content.Segmentation, data []content.EmbeddingData) error {
	return s.IndexEmbeddingsWithLexical(ctx, org, v, seg, data, nil)
}

// IndexEmbeddingsWithLexical attaches a Version's vectors and, when lexical is
// non-empty, updates only Segment.LexicalText on the projected objects without
// recreating vectors or re-chunking before committing enrichment.
func (s Indexer) IndexEmbeddingsWithLexical(ctx context.Context, org string, v content.Version, seg content.Segmentation, data []content.EmbeddingData, lexical []content.SegmentLexicalUpdate) error {
	eligible, err := s.Content.EnrichmentEligible(ctx, org, v.ID)
	if err != nil {
		return err
	}
	if !eligible {
		return s.Content.EnrichmentProgress(ctx, org, v.ID, "idle", "")
	}
	r, g, err := processing.VersionRoute(ctx, org, v, s.Content, s.Routing)
	if err != nil {
		return err
	}
	if content.CheckCoverage(seg, g, data) != nil {
		// Derived for a generation of other spaces: routing moved meanwhile.
		return ErrRouteChanged
	}
	publish, err := s.Content.ReconcileServingEnrichment(ctx, org, seg, g)
	if err != nil || !publish {
		return err
	}
	if err = s.Projection.PublishEmbeddings(ctx, g, org, data); err != nil {
		return s.enrichmentFailure(ctx, org, v.ID, err)
	}
	if len(lexical) > 0 {
		updater, ok := s.Projection.(LexicalProjection)
		if !ok {
			return errors.New("projection does not support lexical text updates")
		}
		if err = updater.UpdateLexicalText(ctx, g, org, r.Source.CorpusID, lexical); err != nil {
			return s.enrichmentFailure(ctx, org, v.ID, err)
		}
	}
	return s.Content.CommitEnrichment(ctx, org, seg, g, data)
}

// An object can disappear between the eligibility check and either write.
// Settle only a confirmed withdrawal or supersession. Otherwise retry the
// original failure, including when the recheck itself failed.
func (s Indexer) enrichmentFailure(ctx context.Context, org, versionID string, err error) error {
	if errors.Is(err, ErrProjectionMissing) {
		if eligible, recheck := s.Content.EnrichmentEligible(ctx, org, versionID); recheck == nil && !eligible {
			return s.Content.EnrichmentProgress(ctx, org, versionID, "idle", "")
		}
	}
	return err
}
