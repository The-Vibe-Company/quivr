package weaviate

import (
	"context"
	"reflect"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// embeddingKey routes embeddings to one tenant of one generation, the scope
// whose callers share a flush context's routing values.
type embeddingKey struct {
	org, corpusID, generation, collection string
	// shard is as publishKey's, of the call's first Version.
	shard int
}

// embeddingRequest is one PublishEmbeddings call waiting in a window.
type embeddingRequest struct {
	g    content.Generation
	org  string
	data []content.EmbeddingData
}

// embeddingCoalescer coalesces bulk-class PublishEmbeddings calls of one
// tenant into PublishEmbeddingsBatch calls. Only requests describing the
// same generation share a window, so every field PublishEmbeddingsBatch
// reads (collection, spaces and their index settings, item keywords) is the
// one each caller passed.
type embeddingCoalescer = coalescer[embeddingKey, embeddingRequest]

func newEmbeddingCoalescer(s *Store, docs int, wait time.Duration) *embeddingCoalescer {
	return &embeddingCoalescer{
		docs: docs, wait: wait, open: map[embeddingKey]*window[embeddingKey, embeddingRequest]{},
		direct: func(ctx context.Context, r embeddingRequest) error {
			return s.publishEmbeddingsDirect(ctx, r.g, r.org, r.data)
		},
		group:      s.publishEmbeddingGroup,
		compatible: func(a, b embeddingRequest) bool { return reflect.DeepEqual(a.g, b.g) },
	}
}

// publishEmbeddingGroup publishes the embeddings of reqs in one
// PublishEmbeddingsBatch call. That call attributes a failed write to every
// document of its chunk, so unless ctx ended or Weaviate is unreachable, the
// failed documents are published again on their own group, halved while all
// of them fail, until each error belongs to the document that causes it. A
// lone document takes the per-document path, so its error is the one
// PublishEmbeddings would return. Publication is idempotent: a document a
// failed call already wrote is reconciled as a replay.
func (s *Store) publishEmbeddingGroup(ctx context.Context, reqs []embeddingRequest, errs []error) {
	r := reqs[0]
	if len(reqs) == 1 {
		errs[0] = s.publishEmbeddingsDirect(ctx, r.g, r.org, r.data)
		return
	}
	data := make([][]content.EmbeddingData, len(reqs))
	for i, req := range reqs {
		data[i] = req.data
	}
	var failed []int
	for i, err := range s.PublishEmbeddingsBatch(ctx, r.g, r.org, data) {
		errs[i] = err
		if err != nil {
			failed = append(failed, i)
		}
	}
	if len(failed) == 0 || ctx.Err() != nil {
		return
	}
	for _, i := range failed {
		if sharedFailure(errs[i]) {
			return
		}
	}
	if len(failed) < len(reqs) {
		retry := make([]embeddingRequest, len(failed))
		retryErrs := make([]error, len(failed))
		for j, i := range failed {
			retry[j] = reqs[i]
		}
		s.publishEmbeddingGroup(ctx, retry, retryErrs)
		for j, i := range failed {
			errs[i] = retryErrs[j]
		}
		return
	}
	mid := len(reqs) / 2
	s.publishEmbeddingGroup(ctx, reqs[:mid], errs[:mid])
	s.publishEmbeddingGroup(ctx, reqs[mid:], errs[mid:])
}
