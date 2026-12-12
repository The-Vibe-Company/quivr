package content

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"golang.org/x/sync/errgroup"
)

// MaxTrustedAcceptBatch bounds canonical writes and lock hold time per transaction
// for both public and trusted first-revision batches.
const MaxTrustedAcceptBatch = 25

type AcceptanceResult struct {
	Receipt Receipt
	Err     error
}

// FirstRevisionBatch carries one receipt per command on commit. On rollback
// it may instead identify candidates for smaller transactions, in input order.
// A candidate still has to pass every check at the time of its own write.
type FirstRevisionBatch struct {
	Receipts   []Receipt
	Candidates []bool
}

type firstRevisionStore interface {
	// A nonzero wait limits contention on each entry. The context also
	// bounds publication locks shared by every entry in the batch.
	AcceptFirstRevisions(ctx context.Context, scope corpus.Scope, commands []Command, entryWait time.Duration) (FirstRevisionBatch, error)
}

// TrustedAcceptBatch accepts independent connector items after their normal
// validation. The adapter can commit first revisions together. An existing
// Record or replay falls back to the ordinary acceptance path in source order.
func (s Service) TrustedAcceptBatch(ctx context.Context, org, corpusID string, commands []Command, concurrency int) []AcceptanceResult {
	scope := corpus.Scope{Organization: org, Corpora: []string{corpusID}}
	results := make([]AcceptanceResult, len(commands))
	for start := 0; start < len(commands); start += MaxTrustedAcceptBatch {
		end := min(start+MaxTrustedAcceptBatch, len(commands))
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
	prepared := normalized[:0]
	entries := make([]preparedEntry, 0, len(commands))
	for i, c := range normalized {
		if results[i].Err == nil {
			prepared = append(prepared, c)
			entries = append(entries, preparedEntry{index: i})
		}
	}
	store, _ := s.Submissions.(firstRevisionStore)
	batch := preparedBatch{
		service: &s, scope: scope, store: store, trusted: true,
		commands: prepared, entries: entries, results: results,
	}
	batch.accept(ctx)
}
