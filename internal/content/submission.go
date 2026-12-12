package content

import (
	"context"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

const (
	batchEntryTimeout    = 5 * time.Second
	batchFallbackReserve = time.Second
	batchLockWait        = 250 * time.Millisecond

	// A small request can expand to 50 MiB of verified text. Keep each
	// speculative write within an ordinary inline batch's working size
	// so one transaction cannot spend every entry's recovery time.
	batchTextBytes = 10 << 20
)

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
	batch := preparedBatch{
		service: &s.service, scope: s.scope, store: store, results: results,
		commands: make([]Command, 0, len(commands)),
		entries:  make([]preparedEntry, 0, len(commands)),
	}
	pendingBytes := 0
	for i, c := range commands {
		if err := ctx.Err(); err != nil {
			results[i].Err = err
			continue
		}
		c.ConnectorInstanceID = ""
		start := time.Now()
		work, cancel := context.WithDeadline(ctx, start.Add(batchEntryTimeout))
		c, err := s.service.prepareAccept(work, s.scope, c)
		cancel()
		if err != nil {
			results[i].Err = err
			continue
		}
		entry := preparedEntry{index: i, remaining: batchEntryTimeout - time.Since(start)}
		size := len(c.Content.Text)
		if c.Manifest != nil {
			for _, part := range c.Manifest.Parts {
				size += len(part.Content.Text)
			}
		}
		if len(batch.commands) > 0 && pendingBytes+size > batchTextBytes {
			batch.accept(ctx)
			clear(batch.commands)
			batch.commands = batch.commands[:0]
			batch.entries = batch.entries[:0]
			pendingBytes = 0
		}
		batch.commands = append(batch.commands, c)
		batch.entries = append(batch.entries, entry)
		pendingBytes += size
	}
	batch.accept(ctx)
}

// Each valid command keeps its original result slot and, for public input,
// the acceptance time left after preparation.
type preparedEntry struct {
	index     int
	remaining time.Duration
}

// A preparedBatch shares the ordered commit path between public requests and
// connector acquisitions, leaving validation errors untouched.
type preparedBatch struct {
	service  *Service
	scope    corpus.Scope
	store    firstRevisionStore
	trusted  bool
	commands []Command
	entries  []preparedEntry
	results  []AcceptanceResult

	// A byte-limit flush releases the text, but a later correction or
	// replay still depends on the earlier write in this group.
	keys    map[string]bool
	sources map[Source]bool
}

// A repeat needs the result of its predecessor. Flush the pending run before
// resolving it and keep later independent commands eligible for batching.
func (b *preparedBatch) accept(ctx context.Context) {
	if len(b.commands) == 0 {
		return
	}
	// Even a one-command flush can have a successor in the same group.
	if b.store == nil || len(b.results) < 2 {
		for i := range b.commands {
			b.acceptOne(ctx, i)
		}
		return
	}
	if b.keys == nil {
		b.keys = make(map[string]bool, len(b.results))
		b.sources = make(map[Source]bool, len(b.results))
	}
	start := 0
	for i, c := range b.commands {
		if b.keys[c.Key] || b.sources[c.Source] {
			b.acceptRun(ctx, start, i)
			b.acceptOne(ctx, i)
			start = i + 1
		}
		b.keys[c.Key], b.sources[c.Source] = true, true
	}
	b.acceptRun(ctx, start, len(b.commands))
}

func (b *preparedBatch) acceptRun(ctx context.Context, start, end int) {
	done, candidates := b.tryBatch(ctx, start, end)
	if done {
		return
	}
	// A correction between two runs must stay between them in the journal.
	// Retry each contiguous fresh run just once. A concurrent winner on the
	// second attempt sends that run to ordinary per-command acceptance.
	for i := start; i < end; {
		next := i + 1
		if len(candidates) == end-start && candidates[i-start] {
			for next < end && candidates[next-start] {
				next++
			}
			if done, _ := b.tryBatch(ctx, i, next); done {
				i = next
				continue
			}
		}
		for ; i < next; i++ {
			b.acceptOne(ctx, i)
		}
	}
}

// End an individual lock wait early. A slow transaction can still finish
// under the shared deadline, leaving time to recover individual commands.
// Charge every participant once per attempt, including smaller retries.
func (b *preparedBatch) attempt(ctx context.Context, start, end int) (FirstRevisionBatch, error) {
	if b.trusted {
		return b.store.AcceptFirstRevisions(ctx, b.scope, b.commands[start:end], 0)
	}
	limit := b.entries[start].remaining
	for _, entry := range b.entries[start+1 : end] {
		limit = min(limit, entry.remaining)
	}
	if limit <= 0 {
		return FirstRevisionBatch{}, nil
	}
	started := time.Now()
	reserve := min(batchFallbackReserve, limit/2)
	work, cancel := context.WithDeadline(ctx, started.Add(limit-reserve))
	defer cancel()
	attempt, err := b.store.AcceptFirstRevisions(work, b.scope, b.commands[start:end], batchLockWait)
	spent := time.Since(started)
	for i := start; i < end; i++ {
		b.entries[i].remaining -= spent
	}
	return attempt, err
}

func (b *preparedBatch) tryBatch(ctx context.Context, start, end int) (handled bool, candidates []bool) {
	if end-start < 2 || ctx.Err() != nil {
		return false, nil
	}
	attempt, err := b.attempt(ctx, start, end)
	if err == nil && attempt.Receipts == nil {
		return false, attempt.Candidates
	}
	// Public commands can still use their remaining time individually.
	// Connector acquisitions surface the error for the affected group.
	if err != nil && !b.trusted {
		return false, nil
	}
	reveal := b.trusted || b.scope.Allows("content:read")
	for i, entry := range b.entries[start:end] {
		index := entry.index
		if err != nil {
			b.results[index].Err = err
			continue
		}
		r := attempt.Receipts[i]
		b.service.received(b.scope, b.commands[start+i], r)
		b.results[index].Receipt = submissionReceipt(r, reveal)
	}
	return true, nil
}

func (b *preparedBatch) acceptOne(ctx context.Context, i int) {
	entry := b.entries[i]
	result := &b.results[entry.index]
	if err := ctx.Err(); err != nil {
		result.Err = err
		return
	}
	if !b.trusted {
		if entry.remaining <= 0 {
			result.Err = context.DeadlineExceeded
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, entry.remaining)
		defer cancel()
	}
	r, err := b.service.acceptPrepared(ctx, b.scope, b.commands[i])
	result.Receipt, result.Err = submissionReceipt(r, b.trusted || b.scope.Allows("content:read")), err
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
