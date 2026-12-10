package plugin

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type documentResult struct {
	vectors [][]float32
	err     error
}

type documentRequest struct {
	queued     time.Time
	ctx        context.Context
	key        documentBatchKey
	inputs     []string
	tokens     int
	invocation string
	result     chan documentResult
}

// documentBatchKey separates Organizations and, within one, the scheduling
// lane, so a bulk passage never rides a live call or holds one back.
type documentBatchKey struct {
	organization string
	lane         string
}

type documentBatch struct {
	dispatchedAt  time.Time
	key           documentBatchKey
	requests      []documentRequest
	items, tokens int
	ctx           context.Context
	// timer first closes the BatchWaitMS window, then, if the batch is held
	// behind an in-flight call, bounds the extra wait.
	timer *time.Timer
	// held marks a batch whose window closed while the Organization already had
	// document calls in flight. dispatched is set once, under documentBatcher.mu,
	// when the batch is committed to a provider call.
	held, dispatched bool
}

const (
	// defaultCoalesceDepth is how many document calls an Organization may have
	// in flight before a batch whose window closed may keep collecting.
	defaultCoalesceDepth = 1
	// defaultCoalesceDemand is how many full batches of work an Organization
	// must have outstanding before holding can pay. Below it, waiting for a
	// call to finish idles callers without filling a batch: 16 callers with two
	// passages each can never form more than one 32-input batch, and making
	// them wait for each other cut throughput by a third in simulation. Above
	// it, a full batch is always reachable and holding fills it. A demand of
	// one fills more at 32 callers but loses a fifth of network-bound
	// throughput there, and changes nothing at 16, 64 or 128.
	// See TestDocumentBatchCoalescePolicies.
	defaultCoalesceDemand = 2
	bulkTextSliceItems    = 64
)

// minCoalesceCap floors the longest a held batch may wait, so a provider round
// trip longer than the batch window does not defeat coalescing.
const minCoalesceCap = 150 * time.Millisecond

// documentBatcher combines only document inputs from the same Organization and
// configured plugin process. Provider admission and throttling remain shared
// with queries. No worker is kept alive when the queue is idle.
//
// Coalescing is queue-aware. A batch whose BatchWaitMS window closes is sent at
// once unless its bulk lane has a call in flight and enough outstanding demand
// to justify coalescing. Sparse traffic and
// modest concurrency therefore pay only the window, as before. Under bulk load
// the batch keeps collecting until it is full, a call completes, or the bounded
// cap elapses. Nothing here is a configuration key: it changes when a call is
// made, never what is embedded.
type documentBatcher struct {
	provider provider
	slots    chan struct{}
	// holdDepth is the in-flight call count at which a closed window is held;
	// zero disables holding and sends every closed window immediately.
	holdDepth int
	// holdDemand is the number of full batches an Organization must have
	// outstanding before a closed window is held; zero ignores demand.
	holdDemand int
	mu         sync.Mutex
	pending    map[documentBatchKey]*documentBatch
	// inflight counts batches committed to a provider call for each lane
	// of an Organization. outstanding counts inputs and tokens still owed.
	inflight    map[documentBatchKey]int
	outstanding map[documentBatchKey]demand
}

type demand struct{ items, tokens int }

func newDocumentBatcher(p provider) *documentBatcher {
	c := p.config
	// A slot is one queued request, typically a few passages. Too few slots
	// stall callers before a batch can fill; each holds only text its caller
	// already owns.
	return &documentBatcher{
		provider:    p,
		slots:       make(chan struct{}, max(1024, c.MaxConcurrentRequests*c.BatchSize)),
		holdDepth:   defaultCoalesceDepth,
		holdDemand:  defaultCoalesceDemand,
		pending:     map[documentBatchKey]*documentBatch{},
		inflight:    map[documentBatchKey]int{},
		outstanding: map[documentBatchKey]demand{},
	}
}

// holdCap is the longest a batch may wait in total, from its first request.
func (b *documentBatcher) holdCap() time.Duration {
	c := b.provider.config
	wait := time.Duration(c.BatchWaitMS) * time.Millisecond
	return min(time.Duration(c.CallBudgetMS)*time.Millisecond/4, max(4*wait, minCoalesceCap))
}

// shouldHoldLocked reports whether a closed window should keep collecting.
// BatchWaitMS == 0 disables batching entirely and is never held, and neither
// is a live batch: an interactive upload pays only the window.
func (b *documentBatcher) shouldHoldLocked(key documentBatchKey) bool {
	c := b.provider.config
	if key.lane == laneLive || b.holdDepth <= 0 || c.BatchWaitMS <= 0 || b.inflight[key] < b.holdDepth {
		return false
	}
	d := b.outstanding[key]
	items := b.holdDemand*c.BatchSize + 1
	if c.BatchSize >= bulkTextSliceItems {
		// With a large batch already in flight, start holding when at least
		// half of another 64-item slice could be queued. Waiting for two
		// full calls' worth of demand sends these partial batches too soon.
		items = min(items, c.BatchSize+bulkTextSliceItems/2)
	}
	return d.items >= items || d.tokens > b.holdDemand*c.BatchTokens
}

// windowClosed runs when a batch's BatchWaitMS window ends.
func (b *documentBatcher) windowClosed(batch *documentBatch) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if batch.dispatched {
		return
	}
	extra := b.holdCap() - time.Duration(b.provider.config.BatchWaitMS)*time.Millisecond
	if extra > 0 && b.shouldHoldLocked(batch.key) {
		batch.held = true
		batch.timer = time.AfterFunc(extra, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.dispatchLocked(batch)
		})
		return
	}
	b.dispatchLocked(batch)
}

// dispatchLocked commits batch to one provider call, at most once. The batch
// stays pending until it holds a provider slot, so it keeps absorbing requests
// while admission is saturated.
func (b *documentBatcher) dispatchLocked(batch *documentBatch) {
	if batch.dispatched {
		return
	}
	batch.dispatched = true
	batch.dispatchedAt = time.Now()
	batch.timer.Stop()
	b.inflight[batch.key]++
	go b.flush(batch)
}

// finish records a completed call and releases a held batch that no longer has
// to wait, so the provider does not idle behind a closed window.
func (b *documentBatcher) finish(key documentBatchKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.inflight[key]--; b.inflight[key] <= 0 {
		delete(b.inflight, key)
	}
	if batch := b.pending[key]; batch != nil && batch.held && !b.shouldHoldLocked(key) {
		b.dispatchLocked(batch)
	}
}

func (b *documentBatcher) embed(ctx context.Context, organization string, inputs []string, tokens int, invocation string) ([][]float32, error) {
	result, err := b.submit(ctx, organization, inputs, invocation, tokens)
	if err != nil {
		return nil, err
	}
	return awaitDocumentResult(ctx, result)
}

func awaitDocumentResult(ctx context.Context, result <-chan documentResult) ([][]float32, error) {
	select {
	case out := <-result:
		return out.vectors, out.err
	case <-ctx.Done():
		return nil, quivrplugin.RetryableIngestError("provider_unavailable", "document embedding cancelled")
	}
}

// submit transfers a bounded subrequest to the queue. Its slot is retained
// until dispatch completes, even when the caller cancels while waiting.
func (b *documentBatcher) submit(ctx context.Context, organization string, inputs []string, invocation string, knownCost ...int) (<-chan documentResult, error) {
	return b.submitWithAdmission(ctx, organization, inputs, invocation, true, knownCost...)
}

// submitWithAdmission returns a nil result and nil error when the queue is
// full and the caller can collect an earlier result before trying again.
func (b *documentBatcher) submitWithAdmission(ctx context.Context, organization string, inputs []string, invocation string, wait bool, knownCost ...int) (<-chan documentResult, error) {
	timing := embeddingTimingFrom(ctx)
	start := timing.start()
	if err := ctx.Err(); err != nil {
		return nil, quivrplugin.RetryableIngestError("provider_unavailable", "document admission cancelled")
	}
	select {
	case b.slots <- struct{}{}:
	default:
		if !wait {
			return nil, nil
		}
		select {
		case b.slots <- struct{}{}:
		case <-ctx.Done():
			if timing != nil {
				timing.add(embeddingSample{admission: time.Since(start)})
			}
			return nil, quivrplugin.RetryableIngestError("provider_unavailable", "document admission cancelled")
		}
	}
	if timing != nil {
		timing.add(embeddingSample{admission: time.Since(start)})
	}
	c := b.provider.config
	var tokens int
	if len(knownCost) > 0 && knownCost[0] >= 0 {
		tokens = knownCost[0]
	} else {
		var err error
		tokens, err = b.provider.inputCosts(ctx, inputs)
		if err != nil {
			<-b.slots
			return nil, err
		}
	}
	key := documentBatchKey{organization: organization, lane: documentLane(ctx)}
	job := documentRequest{queued: timing.start(), ctx: ctx, key: key, inputs: inputs, tokens: tokens, invocation: invocation, result: make(chan documentResult, 1)}
	b.mu.Lock()
	batch := b.pending[key]
	if batch != nil && (batch.items+len(inputs) > c.BatchSize || batch.tokens+tokens > c.BatchTokens) {
		delete(b.pending, key)
		b.dispatchLocked(batch)
		batch = nil
	}
	if batch == nil {
		batch = &documentBatch{key: key, ctx: context.WithoutCancel(ctx)}
		b.pending[key] = batch
		batch.timer = time.AfterFunc(time.Duration(c.BatchWaitMS)*time.Millisecond, func() { b.windowClosed(batch) })
	}
	batch.requests = append(batch.requests, job)
	d := b.outstanding[key]
	b.outstanding[key] = demand{d.items + len(inputs), d.tokens + tokens}
	batch.items += len(inputs)
	batch.tokens += tokens
	if batch.items == c.BatchSize || batch.tokens == c.BatchTokens {
		delete(b.pending, key)
		b.dispatchLocked(batch)
	}
	b.mu.Unlock()
	return job.result, nil
}

func (b *documentBatcher) flush(batch *documentBatch) {
	defer b.finish(batch.key)
	ctx, cancel := context.WithTimeout(batch.ctx, time.Duration(b.provider.config.CallBudgetMS)*time.Millisecond)
	defer cancel()
	// Keep collecting into this bounded batch while another provider call
	// occupies admission. Sparse traffic waits only the configured window.
	err := b.provider.gate.acquire(ctx, "document")
	admittedAt := time.Now()
	b.mu.Lock()
	if b.pending[batch.key] == batch {
		delete(b.pending, batch.key)
	}
	requests := batch.requests
	b.mu.Unlock()
	for _, job := range requests {
		recordBatchWait(job.ctx, job.queued, batch.dispatchedAt, admittedAt)
	}
	if err != nil {
		for _, job := range requests {
			b.reply(job, documentResult{err: quivrplugin.RetryableIngestError("provider_unavailable", "provider admission cancelled")})
		}
		return
	}
	active := requests[:0]
	for _, job := range requests {
		if job.ctx.Err() == nil {
			active = append(active, job)
		} else {
			b.reply(job, documentResult{err: job.ctx.Err()})
		}
	}
	if len(active) == 0 {
		b.provider.gate.release()
		return
	}
	b.send(ctx, active, true)
}

func (b *documentBatcher) send(ctx context.Context, jobs []documentRequest, admitted bool) {
	// A caller may cancel during a shared call or an earlier refusal probe.
	// Remove it before making another request, and settle its queue slot once.
	active := jobs[:0]
	for _, job := range jobs {
		if job.ctx.Err() != nil {
			b.reply(job, documentResult{err: job.ctx.Err()})
		} else {
			active = append(active, job)
		}
	}
	jobs = active
	if len(jobs) == 0 {
		if admitted {
			b.provider.gate.release()
		}
		return
	}
	inputs := jobs[0].inputs
	invocations := []string{jobs[0].invocation}
	totalTokens := jobs[0].tokens
	if len(jobs) > 1 {
		count := len(inputs)
		for _, job := range jobs[1:] {
			count += len(job.inputs)
			totalTokens += job.tokens
		}
		inputs = make([]string, 0, count)
		invocations = make([]string, 0, len(jobs))
		for _, job := range jobs {
			inputs = append(inputs, job.inputs...)
			invocations = append(invocations, job.invocation)
		}
	}
	var shared *embeddingTiming
	for _, job := range jobs {
		if embeddingTimingFrom(job.ctx) != nil {
			shared = &embeddingTiming{}
			break
		}
	}
	callCtx := ctx
	if shared != nil || embeddingTimingFrom(ctx) != nil {
		callCtx = context.WithValue(ctx, embeddingTimingKey{}, shared)
	}
	vectors, err := b.provider.requestWithCost(callCtx, inputs, "document", invocations, admitted, &totalTokens)
	if shared != nil {
		sample := shared.snapshot()
		for _, job := range jobs {
			embeddingTimingFrom(job.ctx).add(sample)
		}
	}
	var refusal *inputRefusal
	if err != nil && len(jobs) > 1 && errors.As(err, &refusal) {
		// A provider may refuse one member of a combined request. Isolate it
		// so healthy Versions do not inherit another Version's refusal.
		half := len(jobs) / 2
		b.send(ctx, jobs[:half], false)
		b.send(ctx, jobs[half:], false)
		return
	}
	offset := 0
	for _, job := range jobs {
		result := documentResult{err: err}
		if err == nil {
			result.vectors = vectors[offset : offset+len(job.inputs)]
		}
		offset += len(job.inputs)
		b.reply(job, result)
	}
}

func (b *documentBatcher) reply(job documentRequest, result documentResult) {
	b.mu.Lock()
	d := b.outstanding[job.key]
	if d.items -= len(job.inputs); d.items <= 0 {
		delete(b.outstanding, job.key)
	} else {
		b.outstanding[job.key] = demand{d.items, d.tokens - job.tokens}
	}
	b.mu.Unlock()
	job.result <- result
	<-b.slots
}
