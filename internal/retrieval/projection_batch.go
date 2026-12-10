package retrieval

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
)

type DocumentProjection = content.DocumentProjection
type UnifiedBatchProjection = content.UnifiedBatchProjection

// EmbeddingBatchProjection is an optional Projection capability that attaches
// the embeddings of several Versions of one generation together. The result
// has one entry per document, in order: the error PublishEmbeddings would
// report for that document's embeddings, nil once they are published.
type EmbeddingBatchProjection interface {
	PublishEmbeddingsBatch(ctx context.Context, g content.Generation, org string, docs [][]content.EmbeddingData) []error
}

func PublishDocuments(ctx context.Context, p content.ProjectionWriter, g content.Generation, org, corpusID string, docs []DocumentProjection) error {
	return content.PublishDocuments(ctx, p, g, org, corpusID, docs)
}

// PublishEmbeddingsBatch attaches each document's embeddings through p's
// batch capability when it has one and otherwise one document at a time.
func PublishEmbeddingsBatch(ctx context.Context, p Projection, g content.Generation, org string, docs [][]content.EmbeddingData) []error {
	if batch, ok := p.(EmbeddingBatchProjection); ok {
		return batch.PublishEmbeddingsBatch(ctx, g, org, docs)
	}
	errs := make([]error, len(docs))
	for i, data := range docs {
		if len(data) > 0 {
			errs[i] = p.PublishEmbeddings(ctx, g, org, data)
		}
	}
	return errs
}

// PublishDocuments batches the search projection and then records the
// documents' catalog metadata together, as Publish does for one document.
func (p MetadataProjection) PublishDocuments(ctx context.Context, g content.Generation, org, corpusID string, docs []DocumentProjection) error {
	if _, ok := p.Projection.(UnifiedBatchProjection); !ok {
		// Publish here records metadata after each document's projection.
		return PublishDocuments(ctx, metadataOnly{p}, g, org, corpusID, docs)
	}
	publishCtx, coverage := observePersonsReplay(ctx, g)
	if err := PublishDocuments(publishCtx, p.Projection, g, org, corpusID, docs); err != nil {
		return err
	}
	return p.saveMetadata(ctx, g, org, docs, coverage)
}

// PublishEmbeddingsBatch forwards to the wrapped projection; embeddings carry
// no catalog metadata.
func (p MetadataProjection) PublishEmbeddingsBatch(ctx context.Context, g content.Generation, org string, docs [][]content.EmbeddingData) []error {
	return PublishEmbeddingsBatch(ctx, p.Projection, g, org, docs)
}

// metadataOnly exposes only the Projection methods of a MetadataProjection,
// so the per-document fallback cannot recurse into its batch methods.
type metadataOnly struct{ p MetadataProjection }

func (m metadataOnly) Publish(ctx context.Context, g content.Generation, org, corpusID, namespace string, v content.Version, seg content.Segmentation) error {
	return m.p.Publish(ctx, g, org, corpusID, namespace, v, seg)
}

func (m metadataOnly) PublishEmbeddings(ctx context.Context, g content.Generation, org string, data []content.EmbeddingData) error {
	return m.p.PublishEmbeddings(ctx, g, org, data)
}

func (m metadataOnly) Search(ctx context.Context, routes []Route, scope corpus.Scope, q Request) ([]content.Candidate, error) {
	return m.p.Search(ctx, routes, scope, q)
}

var (
	_ UnifiedBatchProjection   = MetadataProjection{}
	_ EmbeddingBatchProjection = MetadataProjection{}
)
