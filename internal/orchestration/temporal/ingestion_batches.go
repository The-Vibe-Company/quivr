package temporal

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"go.opentelemetry.io/otel/trace"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
)

const ingestionBatchWorkflow = "process-ingestion-batch-v1"
const ingestionBatchActivity = "process-receipt-batch-v1"
const ingestionBatchReleaseActivity = "release-receipt-batch-v1"

// A receipt holds one of ingestionReceiptConcurrency Stage-1 slots (pin, Run,
// normalization) only until it is retrieval_ready. Its Stage-2 enrichment then
// holds one of ingestionEnrichConcurrency slots, so slow embedders never keep
// ready receipts from freeing Stage-1 slots for their siblings.
const ingestionReceiptConcurrency = 16
const ingestionEnrichConcurrency = 16

// Two waves of sixteen receipts cover a full batch in each stage. Four
// activities admit at most 64 receipts per worker per stage; provider admission
// remains independently bounded. Each receipt keeps its per-step deadlines; a
// silent worker is recovered by the heartbeat bound.
const ingestionBatchTimeout = 4 * (30*time.Second + maxNormalizationRounds*(normalizationActivityTimeout+30*time.Second) + enrichmentActivityTimeout)

// Remaining indexes belong to this activity's input. A nil result from an
// older history means all receipts completed, preserving its release command.
type ingestionBatchResult struct{ Remaining []int }

func ingestionBatch(ctx workflow.Context, in content.DispatchBatch) error {
	ctx = workflow.WithActivityOptions(ctx, activityPolicy{Timeout: ingestionBatchTimeout, Heartbeat: stepHeartbeatTimeout, RetryInterval: 10 * time.Second}.options())
	for len(in.Receipts) > 0 {
		var result ingestionBatchResult
		if err := workflow.ExecuteActivity(ctx, ingestionBatchActivity, in).Get(ctx, &result); err != nil {
			return err
		}
		pending := make(map[int]bool, len(result.Remaining))
		for _, i := range result.Remaining {
			pending[i] = true
		}
		completed, remaining := in, in
		completed.Receipts, remaining.Receipts = nil, nil
		for i, receipt := range in.Receipts {
			if pending[i] {
				remaining.Receipts = append(remaining.Receipts, receipt)
			} else {
				completed.Receipts = append(completed.Receipts, receipt)
			}
		}
		// Only release receipts whose completion is now in workflow history.
		// A poisoned sibling retains its own plan without holding finished work.
		release := workflow.WithActivityOptions(ctx, activityPolicy{Timeout: 30 * time.Second, Heartbeat: stepHeartbeatTimeout, RetryInterval: 10 * time.Second}.options())
		if err := workflow.ExecuteActivity(release, ingestionBatchReleaseActivity, completed).Get(release, nil); err != nil {
			return err
		}
		in = remaining
	}
	return nil
}

func registerIngestionBatches(w worker.Registry, steps Steps, pins Pinner) {
	w.RegisterWorkflowWithOptions(ingestionBatch, workflow.RegisterOptions{Name: ingestionBatchWorkflow})
	w.RegisterActivityWithOptions(func(ctx context.Context, in content.DispatchBatch) (ingestionBatchResult, error) {
		batchClass := in.WorkQueue
		if !workqueue.Valid(batchClass) {
			batchClass = workqueue.Class(ctx)
		}
		ctx = workqueue.WithClass(ctx, batchClass)
		limiter := workqueue.BulkLimiterFrom(ctx)
		isBulk := batchClass == workqueue.Bulk
		if !isBulk {
			limiter.EnterLive()
			defer limiter.LeaveLive()
		}
		if batches, ok := steps.(interface {
			BeginIngestionBatch(context.Context) (context.Context, func())
		}); ok {
			var closeBatch func()
			ctx, closeBatch = batches.BeginIngestionBatch(ctx)
			defer closeBatch()
		}
		var completed []int
		if activity.HasHeartbeatDetails(ctx) {
			if err := activity.GetHeartbeatDetails(ctx, &completed); err != nil {
				return ingestionBatchResult{}, err
			}
		}
		var mu sync.Mutex
		done := make([]bool, len(in.Receipts))
		for _, i := range completed {
			if i >= 0 && i < len(done) {
				done[i] = true
			}
		}
		// Completions only mark progress; the ticker records it, so a large
		// batch costs one heartbeat per period instead of one per receipt.
		// Progress since the last tick is recorded before a failed attempt
		// returns, and a lost tick only replays receipts with the same plan.
		beat := func() { mu.Lock(); defer mu.Unlock(); activity.RecordHeartbeat(ctx, append([]int(nil), completed...)) }
		beat()
		finished := make(chan struct{})
		defer close(finished)
		go func() {
			ticker := time.NewTicker(stepHeartbeatTimeout / 3)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					beat()
				case <-finished:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
		var pendingPins []WorkPin
		if batch, ok := pins.(BatchPinner); ok && ctx.Err() == nil {
			work := make([]WorkRef, 0, len(done))
			for i, receipt := range in.Receipts {
				if !done[i] {
					work = append(work, WorkRef{Organization: receipt.Organization, ID: receipt.ReceiptID})
				}
			}
			if len(work) > 0 {
				var err error
				pendingPins, err = batch.PinAll(ctx, workIngestion, work)
				if err != nil {
					return ingestionBatchResult{}, err
				}
				if pendingPins != nil && len(pendingPins) != len(work) {
					return ingestionBatchResult{}, errors.New("batch pinner returned the wrong number of pins")
				}
			}
		}
		var stage1, enrich chan struct{}
		if !isBulk {
			stage1 = make(chan struct{}, ingestionReceiptConcurrency)
			enrich = make(chan struct{}, ingestionEnrichConcurrency)
		}
		var wg sync.WaitGroup
		var failures []error
	admit:
		for i := range done {
			if done[i] {
				continue
			}
			if ctx.Err() != nil {
				break admit
			}
			var releaseBulk func(error)
			if isBulk {
				var err error
				releaseBulk, err = limiter.Acquire(ctx)
				if err != nil {
					break admit
				}
				if ctx.Err() != nil {
					releaseBulk(context.Canceled)
					break admit
				}
			} else {
				select {
				case stage1 <- struct{}{}:
				case <-ctx.Done():
					break admit
				}
				// select picks at random when cancellation and a free slot are
				// both ready; a cancelled batch admits no further receipt.
				if ctx.Err() != nil {
					<-stage1
					break admit
				}
			}
			var pin WorkPin
			if len(pendingPins) > 0 {
				pin, pendingPins = pendingPins[0], pendingPins[1:]
			}
			wg.Go(func() {
				var lanes receiptLanes
				if !isBulk {
					lanes = receiptLanes{retrievalReady: sync.OnceFunc(func() { <-stage1 }), enrich: enrich}
					defer lanes.retrievalReady()
				}
				var err, limiterErr error
				if err = ctx.Err(); err == nil {
					err = processBatchedReceipt(ctx, steps, pins, in.Receipts[i], lanes, pin)
					limiterErr = err
				} else {
					limiterErr = context.Canceled
				}
				if releaseBulk != nil {
					releaseBulk(limiterErr)
				}
				mu.Lock()
				if err == nil {
					done[i] = true
					completed = append(completed, i)
				} else {
					failures = append(failures, err)
				}
				mu.Unlock()
			})
		}
		wg.Wait()
		if len(completed) > 0 && ctx.Err() == nil {
			result := ingestionBatchResult{}
			for i, complete := range done {
				if !complete {
					result.Remaining = append(result.Remaining, i)
				}
			}
			return result, nil
		}
		// Retries resume from the last recorded details; record completions
		// the ticker has not reported yet.
		beat()
		return ingestionBatchResult{}, errors.Join(append(failures, ctx.Err())...)
	}, activity.RegisterOptions{Name: ingestionBatchActivity})
	w.RegisterActivityWithOptions(func(ctx context.Context, in content.DispatchBatch) error {
		return heartbeating(ctx, stepHeartbeatTimeout/3, func() error {
			return releaseReceipts(ctx, pins, in.Receipts)
		})
	}, activity.RegisterOptions{Name: ingestionBatchReleaseActivity})
}

// WorkRef names one piece of pinned work of a known kind.
type WorkRef struct{ Organization, ID string }

// WorkPin attaches a persisted work pin to the receipt's processing context.
type WorkPin func(context.Context) (context.Context, error)

// BatchPinner optionally persists pins in one transaction. It returns one pin
// per work item in input order, or nil to use the per-receipt Pinner.
type BatchPinner interface {
	PinAll(ctx context.Context, kind string, work []WorkRef) ([]WorkPin, error)
}

// BatchReleaser is an optional Pinner extension that releases many pieces of
// work of one kind in one round trip.
type BatchReleaser interface {
	ReleaseAll(ctx context.Context, kind string, work []WorkRef) error
}

// releaseFanOut bounds concurrent Release calls for a Pinner without
// BatchReleaser.
const releaseFanOut = 8

// releaseReceipts forgets the pins of completed receipts. Release is
// idempotent: a crash or dependency failure can retry already released
// receipts without replaying their processing.
func releaseReceipts(ctx context.Context, pins Pinner, receipts []content.Dispatch) error {
	if len(receipts) == 0 {
		return nil
	}
	if batch, ok := pins.(BatchReleaser); ok {
		work := make([]WorkRef, len(receipts))
		for i, receipt := range receipts {
			work[i] = WorkRef{Organization: receipt.Organization, ID: receipt.ReceiptID}
		}
		return batch.ReleaseAll(ctx, workIngestion, work)
	}
	slots := make(chan struct{}, releaseFanOut)
	errs := make([]error, len(receipts))
	var wg sync.WaitGroup
	for i, receipt := range receipts {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return errors.Join(append(errs, ctx.Err())...)
		}
		wg.Go(func() {
			defer func() { <-slots }()
			errs[i] = pins.Release(telemetry.Restore(ctx, receipt.TraceContext), workIngestion, receipt.Organization, receipt.ReceiptID)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// receiptLanes moves one receipt from Stage 1 to Stage 2.
type receiptLanes struct {
	retrievalReady func()        // frees the receipt's Stage-1 slot; idempotent
	enrich         chan struct{} // bounds concurrent Stage-2 enrichment
}

func processBatchedReceipt(ctx context.Context, steps Steps, pins Pinner, in content.Dispatch, lanes receiptLanes, pin WorkPin) error {
	return workqueue.Track(ctx, in.Organization, "ingestion", in.ReceiptID, in.ReceiptID, func(ctx context.Context) error {
		return processReceipt(ctx, steps, pins, in, lanes, pin)
	})
}

// processReceipt runs both stages under one trace, pin and lease. A cancelled
// batch stops after the current step instead of starting another one.
func processReceipt(ctx context.Context, steps Steps, pins Pinner, in content.Dispatch, lanes receiptLanes, pin WorkPin) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent := trace.SpanContextFromContext(ctx)
	ctx, span := telemetry.Start(telemetry.Restore(ctx, in.TraceContext), "ingestion.receipt", trace.WithLinks(trace.Link{SpanContext: parent}))
	defer span.End()
	if pin == nil {
		pin = func(ctx context.Context) (context.Context, error) {
			return pins.Pin(ctx, workIngestion, in.Organization, in.ReceiptID)
		}
	}
	pinned, err := pin(ctx)
	if err != nil {
		return err
	}
	derive := func(run func(context.Context) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt, cancel := context.WithTimeoutCause(pinned, 30*time.Second, workqueue.ErrDeriveBudgetExpired)
		err := run(attempt)
		cause := context.Cause(attempt)
		cancel()
		if cause != workqueue.ErrDeriveBudgetExpired {
			return err
		}
		queue := workqueue.Class(ctx)
		slog.WarnContext(ctx, "receipt derive budget expired", "receipt_id", in.ReceiptID, "work_queue", queue)
		if queue == workqueue.Bulk {
			workqueue.BulkLimiterFrom(ctx).RecordDeriveBudgetExpiry()
		}
		if errors.Is(err, content.ErrNormalizationPending) {
			return err
		}
		if err == nil {
			err = context.DeadlineExceeded
		}
		return errors.Join(err, cause)
	}
	normalize := func(run func(context.Context) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt, cancel := context.WithTimeout(pinned, normalizationActivityTimeout)
		defer cancel()
		return run(attempt)
	}
	if stage1, ok := steps.(interface {
		RunStage1(context.Context, string, string, func(func(context.Context) error) error, func(func(context.Context) error) error, int) error
	}); ok {
		err = stage1.RunStage1(ctx, in.Organization, in.ReceiptID, derive, normalize, maxNormalizationRounds)
	} else {
		// Steps used outside the production processor may still expose the
		// separately timed activity entry points.
		err = content.RunNormalizationRounds(ctx, maxNormalizationRounds, func(int) error {
			return derive(func(attempt context.Context) error { return steps.Run(attempt, in.Organization, in.ReceiptID) })
		}, func() error {
			return normalize(func(attempt context.Context) error { return steps.Normalize(attempt, in.Organization, in.ReceiptID) })
		})
	}
	if errors.Is(err, content.ErrNormalizationRoundsExceeded) {
		return temporal.NewNonRetryableApplicationError("normalization recorded no outcome", "NormalizationRoundsExceeded", nil)
	}
	if err != nil {
		return err
	}
	// The receipt is retrieval_ready: a sibling takes its Stage-1 slot while it
	// waits for an enrichment slot.
	if lanes.retrievalReady != nil {
		lanes.retrievalReady()
	}
	if lanes.enrich != nil {
		select {
		case lanes.enrich <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		defer func() { <-lanes.enrich }()
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	attempt, cancel := context.WithTimeout(pinned, enrichmentActivityTimeout)
	err = steps.Enrich(attempt, in.Organization, in.ReceiptID)
	cancel()
	if err != nil {
		return err
	}
	// The activity records completion before the workflow releases this pin.
	// An interrupted activity may replay this receipt using the same plan.
	return nil
}
