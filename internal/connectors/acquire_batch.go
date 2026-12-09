package connectors

import (
	"context"
	"errors"
	"slices"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"golang.org/x/sync/errgroup"
)

type batchIngestor interface {
	TrustedAcceptBatch(ctx context.Context, org, corpus string, commands []content.Command, concurrency int) []content.AcceptanceResult
}

// Only independent items can share this path. A page with repeated Record Keys
// or withdrawals uses the regular per-key submission path and its ordering.
func (a Acquirer) submitBatchedPage(ctx context.Context, org string, rc runContext, items []Item, workers int, batch batchIngestor) []submissionResult {
	keys := make(map[string]bool, len(items))
	for _, item := range items {
		if item.Withdraw || keys[item.RecordKey] {
			return nil
		}
		keys[item.RecordKey] = true
	}
	results := make([]submissionResult, len(items))
	offset := 0
	for chunk := range slices.Chunk(items, content.MaxTrustedAcceptBatch) {
		window := results[offset : offset+len(chunk)]
		a.submitBatch(ctx, org, rc, chunk, workers, batch, window)
		for _, result := range window {
			if submissionStopsPage(result.err) {
				return results
			}
		}
		offset += len(chunk)
	}
	return results
}

func (a Acquirer) submitBatch(ctx context.Context, org string, rc runContext, items []Item, workers int, batch batchIngestor, results []submissionResult) {
	prepared := make([]content.Command, len(items))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(workers)
	for i, item := range items {
		if groupCtx.Err() != nil {
			if err := ctx.Err(); err != nil {
				results[i].err = err
			} else {
				results[i].err = errSkipped
			}
			continue
		}
		group.Go(func() error {
			if groupCtx.Err() != nil {
				if err := ctx.Err(); err != nil {
					results[i].err = err
					return err
				}
				results[i].err = errSkipped
				return nil
			}
			size, command, err := a.prepareSubmission(groupCtx, org, rc, item)
			if submissionStopsPage(err) {
				if errors.Is(err, context.Canceled) && ctx.Err() == nil && groupCtx.Err() != nil {
					results[i].err = errSkipped
					return nil
				}
				results[i] = submissionResult{size: size, err: err}
				return err
			}
			results[i].size, prepared[i], results[i].err = size, command, err
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return
	}

	commands := make([]content.Command, 0, len(prepared))
	indices := make([]int, 0, len(prepared))
	for i, command := range prepared {
		if submissionStopsPage(results[i].err) {
			break
		}
		if results[i].err == nil {
			commands = append(commands, command)
			indices = append(indices, i)
		}
	}
	if len(commands) == 0 {
		return
	}
	done := a.measure(rc.timing, stageAccept)
	accepted := batch.TrustedAcceptBatch(ctx, org, rc.target.CorpusID, commands, workers)
	done()
	for i, index := range indices {
		results[index].receipt, results[index].err = accepted[i].Receipt, accepted[i].Err
	}
}
