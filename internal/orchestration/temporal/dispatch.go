package temporal

import (
	"context"
	"errors"
	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"log/slog"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/routing"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// Intent is a committed request to start work. Its source owns acknowledgement
// and failure recovery; the dispatcher owns Temporal's start/duplicate protocol.
type Intent interface {
	Start() (client.StartWorkflowOptions, string, interface{})
	Complete(context.Context) error
	Retry(context.Context) error
	Context(context.Context) context.Context
}

type IntentSource interface {
	Claim(context.Context) ([]Intent, error)
}

type intentSource func(context.Context) ([]Intent, error)

func (s intentSource) Claim(ctx context.Context) ([]Intent, error) { return s(ctx) }

// batchSource is a source whose claims return at most limit intents. A claim
// that fills the limit signals a backlog, so its lane claims again at once.
type batchSource struct {
	intentSource
	limit int
}

func (s batchSource) ClaimLimit() int { return s.limit }

type dispatchIntent struct {
	traceContext    string
	options         client.StartWorkflowOptions
	name            string
	input           interface{}
	complete, retry func(context.Context) error
}

func (i dispatchIntent) Context(ctx context.Context) context.Context {
	return telemetry.Restore(ctx, i.traceContext)
}
func (i dispatchIntent) Start() (client.StartWorkflowOptions, string, interface{}) {
	return i.options, i.name, i.input
}
func (i dispatchIntent) Complete(ctx context.Context) error { return i.complete(ctx) }
func (i dispatchIntent) Retry(ctx context.Context) error    { return i.retry(ctx) }

const dispatchAttempt = 3 * time.Second

// dispatchSettle bounds the acknowledgement or recovery write that follows a
// start. It runs detached from the attempt, so a start that consumed the whole
// attempt still settles; process drain keeps its own grace bound.
const dispatchSettle = 3 * time.Second
const ingestionDispatchBatch = 8
const ingestionStartConcurrency = 8
const operationDispatchBatch = 32

// backgroundStartConcurrency bounds in-flight starts on the connector,
// evaluation and serving-projection lanes. Each of their intents owns a stable
// workflow ID and settles independently, so a claim's starts need no order;
// one slow Temporal RPC no longer serializes up to 32 starts behind it.
const backgroundStartConcurrency = 8

// One dispatcher runs independent source lanes. A stalled connector start
// cannot hold receipts or operations behind its deadline; all lanes share the
// same bounded batch/start protocol.
func (r *Runtime) dispatch(ctx context.Context) {
	var lanes sync.WaitGroup
	poll := func(period time.Duration, source IntentSource, starts int) {
		lanes.Add(1)
		go func() { defer lanes.Done(); r.pollIntents(ctx, period, source, starts) }()
	}
	classes := r.Queues.Queues
	if classes == nil {
		classes = []string{workqueue.Live, workqueue.Bulk}
	}
	for _, q := range classes {
		poll(200*time.Millisecond, r.ingestionIntents(q), ingestionStartConcurrency)
		if q == workqueue.Bulk {
			poll(200*time.Millisecond, r.operationIntents(), 1)
		}
		if r.Connectors != nil {
			poll(500*time.Millisecond, r.connectorIntents(q), backgroundStartConcurrency)
		}
		if r.Evaluation != nil {
			poll(time.Second, r.ingestionEvaluationIntents(q), backgroundStartConcurrency)
			if r.Evaluation.Serving != nil {
				poll(200*time.Millisecond, r.servingProjectionIntents(q), backgroundStartConcurrency)
			}
		}
	}
	lanes.Wait()
}

// pollIntents claims once per period. A claim that filled its source's batch
// and settled every start claims again without waiting for the ticker, so a
// backlog drains at start speed; a partial, failed or expired batch waits.
func (r *Runtime) pollIntents(ctx context.Context, period time.Duration, source IntentSource, starts int) {
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			return
		}
		attempt, cancel := context.WithTimeout(lifecycle.WorkContext(ctx), dispatchAttempt)
		full := r.dispatchBatch(attempt, source, starts)
		cancel()
		if full {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}

}

// dispatchBatch starts only the claimed arrival-ordered batch, with bounded
// parallelism. It joins all attempts before another claim; an expired attempt
// leaves unstarted receipts leased for recovery under the same workflow IDs.
// It reports whether the claim filled the source's limit and every start was
// acknowledged, so more work is likely waiting.
func (r *Runtime) dispatchBatch(ctx context.Context, source IntentSource, starts int) bool {
	batch, err := source.Claim(ctx)
	if err != nil {
		slog.Warn("background intents temporarily unavailable")
		return false
	}
	limited, ok := source.(interface{ ClaimLimit() int })
	full := ok && len(batch) > 0 && len(batch) >= limited.ClaimLimit()
	if starts == 1 {
		for _, intent := range batch {
			if ctx.Err() != nil {
				return false
			}
			if !r.dispatchIntent(ctx, intent) {
				full = false
			}
		}
		return full && ctx.Err() == nil
	}
	pending := make(chan Intent, len(batch))
	for _, intent := range batch {
		pending <- intent
	}
	close(pending)
	var running sync.WaitGroup
	var settled sync.Mutex
	for i := 0; i < min(starts, len(batch)); i++ {
		running.Go(func() {
			for intent := range pending {
				if ctx.Err() != nil {
					settled.Lock()
					full = false
					settled.Unlock()
					return
				}
				if !r.dispatchIntent(ctx, intent) {
					settled.Lock()
					full = false
					settled.Unlock()
				}
			}
		})
	}
	running.Wait()
	return full && ctx.Err() == nil
}

// dispatchIntent settles every start with its source. An accepted start is
// acknowledged even when the attempt expires before or during that write, and
// a failed start or acknowledgement always reaches Retry on a live, bounded
// context. It reports whether the start was acknowledged.
func (r *Runtime) dispatchIntent(ctx context.Context, intent Intent) bool {
	options, name, input := intent.Start()
	ctx = intent.Context(ctx)
	_, err := r.Client.ExecuteWorkflow(ctx, options, name, input)
	var already *serviceerror.WorkflowExecutionAlreadyStarted
	if err == nil || errors.As(err, &already) {
		err = acknowledge(ctx, intent)
	}
	if err != nil {
		_ = settle(ctx, intent.Retry)
		slog.WarnContext(ctx, "background dispatch pending", "workflow_id", options.ID)
		return false
	}
	return true
}

// acknowledge records an accepted start with its source. The hot path writes
// on the live attempt, because detaching every acknowledgement costs a timer
// and five allocations per start. An attempt that ended before or during that
// write gets one detached write instead, so an accepted workflow is never
// reported as retrying/dispatch_unavailable. Every source's acknowledgement is
// idempotent, so repeating one whose first commit was cut short is safe.
func acknowledge(ctx context.Context, intent Intent) error {
	if ctx.Err() == nil {
		err := intent.Complete(ctx)
		if err == nil || !attemptEnded(ctx, err) {
			return err
		}
	}
	return settle(ctx, intent.Complete)
}

// attemptEnded reports whether err came from the attempt's own deadline or
// cancellation rather than from the source.
func attemptEnded(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// settle runs a source write on a bounded context detached from the attempt's
// cancellation; trace and lifecycle values are retained.
func settle(ctx context.Context, write func(context.Context) error) error {
	ctx, cancel := lifecycle.CleanupContext(ctx, dispatchSettle)
	defer cancel()
	return write(ctx)
}

func (r *Runtime) ingestionIntents(classes ...string) IntentSource {
	return batchSource{limit: ingestionDispatchBatch, intentSource: func(ctx context.Context) ([]Intent, error) {
		if len(classes) > 0 {
			ctx = workqueue.WithClass(ctx, classes[0])
		}
		batch, err := r.Store.ClaimIngestionBatches(ctx, ingestionDispatchBatch)
		if err != nil {
			return nil, err
		}
		intents := make([]Intent, 0, len(batch))
		for _, b := range batch {
			intents = append(intents, dispatchIntent{
				traceContext: b.Receipts[0].TraceContext,
				options:      client.StartWorkflowOptions{ID: b.ID, TaskQueue: workqueue.TaskQueue(b.WorkQueue), WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE},
				name:         ingestionBatchWorkflow, input: b,
				complete: func(ctx context.Context) error {
					return r.Store.IngestionBatchDispatched(workqueue.WithClass(ctx, b.WorkQueue), b.ID)
				},
				retry: func(ctx context.Context) error {
					for _, d := range b.Receipts {
						if err := r.Store.Progress(ctx, d.Organization, d.ReceiptID, "retrying", "dispatch_unavailable"); err != nil {
							return err
						}
					}
					return nil
				},
			})
		}
		return intents, nil
	}}
}

func (r *Runtime) operationIntents() IntentSource {
	return batchSource{limit: operationDispatchBatch, intentSource: func(ctx context.Context) ([]Intent, error) {
		batch, err := r.Store.ClaimOperations(ctx, operationDispatchBatch)
		if err != nil {
			return nil, err
		}
		intents := make([]Intent, 0, len(batch))
		for _, d := range batch {
			name, queue := rebuildWorkflowName, workqueue.TaskQueue(workqueue.Bulk)
			switch d.Kind {
			case routing.KindPromotion, routing.KindActivation, routing.KindRollback:
				name = routingWorkflowName
			case operations.KindBackfill:
				name = backfillWorkflowName
			case operations.KindQuarantineReprocess:
				name = reprocessWorkflowName
			}
			intents = append(intents, dispatchIntent{traceContext: d.TraceContext,
				// IDs deliberately retain the legacy per-kind name, independent of the
				// shared workflow implementation, including completed executions.
				options: client.StartWorkflowOptions{ID: content.StableID(name, d.Organization, d.OperationID), TaskQueue: queue, WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE},
				name:    name, input: RebuildInput{Organization: d.Organization, OperationID: d.OperationID},
				complete: func(ctx context.Context) error { return r.Store.OperationDispatched(ctx, d) },
				retry:    func(context.Context) error { return nil }, // Lease expiry recovers it.
			})
		}
		return intents, nil
	}}
}

func (r *Runtime) connectorIntents(classes ...string) IntentSource {
	return intentSource(func(ctx context.Context) ([]Intent, error) {
		if len(classes) > 0 {
			ctx = workqueue.WithClass(ctx, classes[0])
		}
		runs, err := r.Connectors.Scheduler.ClaimConnectorRuns(ctx, connectorLease, 20)
		if err != nil {
			return nil, err
		}
		intents := make([]Intent, 0, len(runs))
		for _, run := range runs {
			intents = append(intents, dispatchIntent{
				options: client.StartWorkflowOptions{ID: acquisitionWorkflowID(run), TaskQueue: connectorTaskQueue, WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY},
				name:    acquireWorkflow, input: AcquireInput{Organization: run.Organization, ConnectorID: run.ConnectorID, Run: run.Run, WorkQueue: run.WorkQueue},
				complete: func(context.Context) error { return nil }, // Run completion advances its schedule.
				retry: func(ctx context.Context) error {
					release, cancel := lifecycle.CleanupContext(ctx, time.Second)
					defer cancel()
					return r.Connectors.Scheduler.ReleaseConnectorRun(release, run)
				},
			})
		}
		return intents, nil
	})
}
