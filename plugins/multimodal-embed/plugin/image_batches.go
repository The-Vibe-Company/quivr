package plugin

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type imageResult struct {
	vectors [][]float32
	err     error
}

// imageRequest is one Version's bounded run of image inputs, all of one kind.
type imageRequest struct {
	queued     time.Time
	ctx        context.Context
	inputs     []imageInput
	invocation string
	result     chan imageResult
}

// imageBatchKey separates Organizations and, within one, pure image inputs
// from joint image+text inputs. A joint input runs the text tower too, so the
// service schedules the two kinds apart; a batch of one kind is never split.
// The scheduling lane separates them too, so a live upload's photo never
// waits in, or lends its lane to, a bulk request.
type imageBatchKey struct {
	organization string
	joint        bool
	paired       bool
	lane         string
}

type imageBatch struct {
	dispatchedAt time.Time
	key          imageBatchKey
	requests     []imageRequest
	items        int
	bytes        int64
	ctx          context.Context
	timer        *time.Timer
	// dispatched is set once, under imageBatcher.mu, when the batch is
	// committed to a provider call.
	dispatched bool
}

// imageBatcher combines image requests of the same Organization and kind from
// concurrent SegmentAndEmbed calls, so Versions with one photo
// can share provider calls. Full batches and single requests with no other
// compatible work dispatch immediately. A short collection window lets bulk
// requests that are already preparing or queued share a provider call.
// Provider admission and throttling stay shared with text and queries.
type imageBatcher struct {
	// provider points at the ingester's provider, so both always share the
	// same client, credentials and admission gate.
	provider  *provider
	slots     chan struct{}
	maxItems  int
	maxBytes  int64
	mu        sync.Mutex
	pending   map[imageBatchKey]*imageBatch
	preparing map[imageBatchKey]int
}

const imageBatchLinger = time.Millisecond

func newImageBatcher(p *provider) *imageBatcher {
	return &imageBatcher{
		provider: p,
		// Each request already holds its image bytes in its caller; the bound
		// only keeps a burst from queueing without limit.
		slots:     make(chan struct{}, max(64, 4*p.config.MaxConcurrentRequests)),
		maxItems:  maxImagesPerRequest,
		maxBytes:  maxImageRequestBytes,
		pending:   map[imageBatchKey]*imageBatch{},
		preparing: map[imageBatchKey]int{},
	}
}

// beginPreparation tracks compatible Versions before they read and encode
// images. Only bulk Versions opt in. Each Version registers once per key.
func (b *imageBatcher) beginPreparation(keys map[imageBatchKey]struct{}) {
	if len(keys) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range keys {
		b.preparing[key]++
	}
}

func (b *imageBatcher) finishPreparation(keys map[imageBatchKey]struct{}) {
	if len(keys) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range keys {
		b.preparing[key]--
		if b.preparing[key] == 0 {
			delete(b.preparing, key)
			if batch := b.pending[key]; batch != nil && len(batch.requests) == 1 {
				b.dispatchLocked(batch)
			}
		}
	}
}

// submit queues inputs, which must fit one provider request. Its slot is held
// until the request is answered, even when the caller cancels first.
func (b *imageBatcher) submit(ctx context.Context, key imageBatchKey, inputs []imageInput, size int64, invocation string) (<-chan imageResult, error) {
	timing := embeddingTimingFrom(ctx)
	start := timing.start()
	select {
	case b.slots <- struct{}{}:
		if timing != nil {
			timing.add(embeddingSample{admission: time.Since(start)})
		}
	case <-ctx.Done():
		if timing != nil {
			timing.add(embeddingSample{admission: time.Since(start)})
		}
		return nil, quivrplugin.RetryableIngestError("provider_unavailable", "image admission cancelled")
	}
	job := imageRequest{queued: timing.start(), ctx: ctx, inputs: inputs, invocation: invocation, result: make(chan imageResult, 1)}
	b.mu.Lock()
	defer b.mu.Unlock()
	batch := b.pending[key]
	if batch != nil && (batch.items+len(inputs) > b.maxItems || batch.bytes+size > b.maxBytes) {
		delete(b.pending, key)
		b.dispatchLocked(batch)
		batch = nil
	}
	if batch == nil {
		batch = &imageBatch{key: key, ctx: context.WithoutCancel(ctx)}
		b.pending[key] = batch
	}
	batch.requests = append(batch.requests, job)
	batch.items += len(inputs)
	batch.bytes += size
	if batch.items >= b.maxItems || batch.bytes >= b.maxBytes {
		delete(b.pending, key)
		b.dispatchLocked(batch)
	} else if b.preparing[key] <= 1 && len(batch.requests) == 1 {
		// The submitting Version itself may be the only one preparing.
		b.dispatchLocked(batch)
	} else if batch.timer == nil && !batch.dispatched {
		linger := min(imageBatchLinger, time.Duration(b.provider.config.BatchWaitMS)*time.Millisecond)
		batch.timer = time.AfterFunc(linger, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.dispatchLocked(batch)
		})
	}
	return job.result, nil
}

// dispatchLocked commits batch to one provider call, at most once. The batch
// stays pending until it holds a provider slot, so it keeps absorbing requests
// while admission is saturated.
func (b *imageBatcher) dispatchLocked(batch *imageBatch) {
	if batch.dispatched {
		return
	}
	batch.dispatched = true
	batch.dispatchedAt = time.Now()
	if batch.timer != nil {
		batch.timer.Stop()
	}
	go b.flush(batch)
}

func (b *imageBatcher) flush(batch *imageBatch) {
	ctx, cancel := context.WithTimeout(batch.ctx, time.Duration(b.provider.config.CallBudgetMS)*time.Millisecond)
	defer cancel()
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
			b.reply(job, imageResult{err: quivrplugin.RetryableIngestError("provider_unavailable", "provider admission cancelled")})
		}
		return
	}
	b.send(ctx, requests, true)
}

func (b *imageBatcher) send(ctx context.Context, jobs []imageRequest, admitted bool) {
	// A caller may cancel during a shared call or an earlier refusal probe.
	active := jobs[:0]
	for _, job := range jobs {
		if job.ctx.Err() != nil {
			b.reply(job, imageResult{err: job.ctx.Err()})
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
	if len(jobs) > 1 {
		count := len(inputs)
		for _, job := range jobs[1:] {
			count += len(job.inputs)
		}
		inputs = make([]imageInput, 0, count)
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
	vectors, err := b.provider.requestImages(callCtx, inputs, "document", invocations, admitted)
	if shared != nil {
		sample := shared.snapshot()
		for _, job := range jobs {
			embeddingTimingFrom(job.ctx).add(sample)
		}
	}
	var refusal *inputRefusal
	if err != nil && len(jobs) > 1 && errors.As(err, &refusal) {
		// The service may refuse one member's image. Isolate it so healthy
		// Versions do not inherit another Version's refusal.
		half := len(jobs) / 2
		b.send(ctx, jobs[:half], false)
		b.send(ctx, jobs[half:], false)
		return
	}
	offset := 0
	for _, job := range jobs {
		result := imageResult{err: err}
		count := len(job.inputs) * imageOutputWidth(job.inputs)
		if err == nil {
			result.vectors = vectors[offset : offset+count]
		}
		offset += count
		b.reply(job, result)
	}
}

func (b *imageBatcher) reply(job imageRequest, result imageResult) {
	job.result <- result
	<-b.slots
}
