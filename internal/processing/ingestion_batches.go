package processing

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

type preparedIndexer interface {
	PrepareIndex(context.Context, string, content.Version, content.Segmentation) (content.Generation, error)
}

type routedPreparedIndexer interface {
	PrepareIndexRouted(context.Context, string, content.Version, content.Segmentation, content.Record, content.Generation) error
}

func (s Service) BeginIngestionBatch(ctx context.Context) (context.Context, func()) {
	return s.Content.BeginIngestionBatch(ctx)
}

func (s Service) runPrepared(ctx context.Context, org, receiptID string) (bool, error) {
	index, ok := s.Retrieval.(preparedIndexer)
	if !ok || s.Plugin == nil || !content.IngestionBatchActive(ctx) {
		return false, nil
	}
	// Reserve time for durable ordinary materialization if preparation fails.
	budget := 20 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)*2/3)
	}
	prepare, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	started := time.Now()
	// Resolve the routed owner first: a paged or combined owner never takes
	// the prepared path, and writing its objects here would only make the
	// ordinary path write (and read back) the same objects again.
	prepares := func(mediaType string) bool { return s.Plugin.PreparesSegments(prepare, mediaType) }
	entry, v, eligible, err := s.Content.PreparePublication(prepare, org, receiptID, prepares)
	if err != nil || !eligible {
		return false, nil
	}
	rt, err := s.route(prepare, org, v)
	if err != nil {
		return false, nil
	}
	if !rt.legacy && !rt.recipeMismatch {
		if err = s.Plugin.Serves(prepare, v, rt.generation); err != nil {
			return false, nil
		}
	}
	bulkLimit := workqueue.BulkLimiterFrom(prepare).Limit()
	deriveCtx, timing := telemetry.StartDeriveTiming(prepare)
	seg, supported, err := s.Plugin.PrepareSegments(deriveCtx, org, entry.Work.Command.Source.CorpusID, v)
	timing.Log(prepare, receiptID, bulkLimit, err != nil)
	if err != nil || !supported {
		return false, nil
	}
	g := rt.publicationGeneration
	if routed, ok := index.(routedPreparedIndexer); ok {
		err = routed.PrepareIndexRouted(prepare, org, v, seg, rt.record, g)
	} else {
		g, err = index.PrepareIndex(prepare, org, v, seg)
	}
	if err != nil {
		return false, nil
	}
	entry.Segmentation, entry.Generation = seg, g
	handled, err := content.EnqueueIngestion(ctx, content.IngestionCommit{Kind: content.CommitPublication, Organization: org, RecordID: v.RecordID, Publication: entry})
	if !handled {
		return false, nil
	}
	if err != nil {
		// The ordinary path remains responsible for durable materialization.
		// Correlate fallback without exposing provider or SQL error contents.
		s.outcome(ctx, org, "baseline", "retrying", receiptID, v, started, "prepared_publication_unavailable")
		return false, nil
	}
	s.outcome(ctx, org, "baseline", "succeeded", receiptID, v, started, "")
	if s.Observer != nil {
		s.Observer.Searchable(ctx, org, receiptID)
	}
	return true, nil
}
