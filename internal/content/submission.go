package content

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

const batchEntryTimeout = 5 * time.Second

// Submitter is a command path bound to the authenticated request's scope.
// It keeps a batch's authorization outside the per-entry acceptance loop.
type Submitter struct {
	service Service
	scope   corpus.Scope
}

func (s Submitter) Accept(ctx context.Context, c Command) (Receipt, error) {
	c.ConnectorInstanceID = ""
	return s.service.accept(ctx, s.scope, c, s.scope.Allows("content:read"))
}

// AcceptBatch accepts commands in input order. Independent first revisions
// can share one transaction. A failed attempt leaves normal acceptance to
// resolve each command under its own deadline.
func (s Submitter) AcceptBatch(ctx context.Context, commands []Command) []AcceptanceResult {
	results := make([]AcceptanceResult, len(commands))
	store, canBatch := s.service.Submissions.(firstRevisionStore)
	if _, enforced := visibility.Principals(ctx); !canBatch || enforced {
		for i, c := range commands {
			if err := ctx.Err(); err != nil {
				results[i].Err = err
				continue
			}
			work, cancel := context.WithTimeout(ctx, batchEntryTimeout)
			results[i].Receipt, results[i].Err = s.Accept(work, c)
			cancel()
		}
		return results
	}

	for start := 0; start < len(commands); start += MaxTrustedAcceptBatch {
		end := min(start+MaxTrustedAcceptBatch, len(commands))
		s.acceptBatchGroup(ctx, store, commands[start:end], results[start:end])
	}
	return results
}

func (s Submitter) acceptBatchGroup(ctx context.Context, store firstRevisionStore, commands []Command, results []AcceptanceResult) {
	prepared := make([]Command, 0, len(commands))
	indices := make([]int, 0, len(commands))
	keys := make(map[string]struct{}, len(commands))
	sources := make(map[Source]struct{}, len(commands))
	independent := true
	for i, c := range commands {
		if err := ctx.Err(); err != nil {
			results[i].Err = err
			continue
		}
		c.ConnectorInstanceID = ""
		work, cancel := context.WithTimeout(ctx, batchEntryTimeout)
		c, err := s.service.prepareAccept(work, s.scope, c)
		cancel()
		if err != nil {
			results[i].Err = err
			continue
		}
		_, sameKey := keys[c.Key]
		_, sameSource := sources[c.Source]
		independent = independent && !sameKey && !sameSource
		keys[c.Key], sources[c.Source] = struct{}{}, struct{}{}
		prepared = append(prepared, c)
		indices = append(indices, i)
	}

	reveal := s.scope.Allows("content:read")
	if independent && len(prepared) > 1 && ctx.Err() == nil {
		work, cancel := context.WithTimeout(ctx, batchEntryTimeout)
		receipts, err := store.AcceptFirstRevisions(work, s.scope, prepared)
		cancel()
		if err == nil && receipts != nil {
			for i, index := range indices {
				s.service.received(s.scope, prepared[i], receipts[i])
				results[index].Receipt = submissionReceipt(receipts[i], reveal)
			}
			return
		}
	}

	for i, index := range indices {
		if err := ctx.Err(); err != nil {
			results[index].Err = err
			continue
		}
		work, cancel := context.WithTimeout(ctx, batchEntryTimeout)
		receipt, err := s.service.acceptPrepared(work, s.scope, prepared[i])
		cancel()
		results[index] = AcceptanceResult{Receipt: submissionReceipt(receipt, reveal), Err: err}
	}
}

func submissionReceipt(receipt Receipt, reveal bool) Receipt {
	if !reveal {
		receipt.RecordID = ""
		receipt.VersionID = ""
		receipt.Availability = nil
	}
	return receipt
}

// Submit authorizes before the transport loads and validates the command.
func (s Service) Submit(scope corpus.Scope, command func(Submitter) error) error {
	if err := scope.Require(corpus.ActionContentAccept); err != nil {
		return err
	}
	return command(Submitter{service: s, scope: scope})
}

// Batch authorizes the envelope once. Each entry retains independent input
// validation, Corpus visibility and idempotent acceptance.
func (s Service) Batch(scope corpus.Scope, commands func(Submitter) error) error {
	if err := scope.Require(corpus.ActionContentBatch); err != nil {
		return err
	}
	return commands(Submitter{service: s, scope: scope})
}
