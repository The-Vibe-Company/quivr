package content

import "context"

// ProjectionWriter publishes a Version's lexical segments and vectors.
type ProjectionWriter interface {
	Publish(context.Context, Generation, string, string, string, Version, Segmentation) error
	PublishEmbeddings(context.Context, Generation, string, []EmbeddingData) error
}

// DocumentProjection is one Version to project into a generation with the
// segmentation it was derived from and the embeddings of its segments.
type DocumentProjection struct {
	Namespace    string
	Version      Version
	Segmentation Segmentation
	Embeddings   []EmbeddingData
}

// UnifiedBatchProjection is an optional Projection capability that publishes
// the lexical objects and the embeddings of several Versions of one Corpus
// together. Its result equals, per document, Publish followed by
// PublishEmbeddings when the document has embeddings, and it may be retried.
type UnifiedBatchProjection interface {
	PublishDocuments(ctx context.Context, g Generation, org, corpusID string, docs []DocumentProjection) error
}

// PublishDocuments publishes docs through p's batch capability when it has
// one and otherwise one document at a time.
func PublishDocuments(ctx context.Context, p ProjectionWriter, g Generation, org, corpusID string, docs []DocumentProjection) error {
	if batch, ok := p.(UnifiedBatchProjection); ok {
		return batch.PublishDocuments(ctx, g, org, corpusID, docs)
	}
	for _, d := range docs {
		if err := p.Publish(ctx, g, org, corpusID, d.Namespace, d.Version, d.Segmentation); err != nil {
			return err
		}
		if len(d.Embeddings) > 0 {
			if err := p.PublishEmbeddings(ctx, g, org, d.Embeddings); err != nil {
				return err
			}
		}
	}
	return nil
}
