package content

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"golang.org/x/sync/errgroup"
)

// MaxTrustedAcceptBatch bounds canonical writes and lock hold time per transaction.
const MaxTrustedAcceptBatch = 100
const maxLiveTrustedAcceptBatch = 25

type AcceptanceResult struct {
	Receipt Receipt
	Err     error
}

type firstRevisionStore interface {
	// A nil slice with no error asks the caller to use normal acceptance.
	AcceptFirstRevisions(context.Context, corpus.Scope, []Command) ([]Receipt, error)
}

// TrustedAcceptBatch accepts independent connector items after their normal
// validation. The adapter can commit first revisions together. An existing
// Record or replay falls back to the ordinary acceptance path in source order.
func (s Service) TrustedAcceptBatch(ctx context.Context, org, corpusID string, commands []Command, concurrency int) []AcceptanceResult {
	scope := corpus.Scope{Organization: org, Corpora: []string{corpusID}}
	results := make([]AcceptanceResult, len(commands))
	limit := maxLiveTrustedAcceptBatch
	if workqueue.Class(ctx) == workqueue.Bulk {
		limit = MaxTrustedAcceptBatch
	}
	for start := 0; start < len(commands); start += limit {
		end := min(start+limit, len(commands))
		s.acceptTrustedGroup(ctx, scope, commands[start:end], results[start:end], concurrency)
	}
	return results
}

func (s Service) acceptTrustedGroup(ctx context.Context, scope corpus.Scope, commands []Command, results []AcceptanceResult, concurrency int) {
	normalized := make([]Command, len(commands))
	var group errgroup.Group
	group.SetLimit(max(1, concurrency))
	for i, command := range commands {
		group.Go(func() error {
			normalized[i], results[i].Err = s.prepareAccept(ctx, scope, command)
			return nil
		})
	}
	_ = group.Wait()
	prepared := make([]Command, 0, len(commands))
	indices := make([]int, 0, len(commands))
	for i, c := range normalized {
		if results[i].Err == nil {
			prepared = append(prepared, c)
			indices = append(indices, i)
		}
	}
	if store, ok := s.Submissions.(firstRevisionStore); ok && len(prepared) > 1 {
		receipts, err := store.AcceptFirstRevisions(ctx, scope, prepared)
		if err != nil || receipts != nil {
			for i, index := range indices {
				results[index].Err = err
				if err == nil {
					results[index].Receipt = receipts[i]
					s.received(scope, prepared[i], receipts[i])
				}
			}
			return
		}
	}
	for i, c := range prepared {
		index := indices[i]
		results[index].Receipt, results[index].Err = s.acceptPrepared(ctx, scope, c)
	}
}
