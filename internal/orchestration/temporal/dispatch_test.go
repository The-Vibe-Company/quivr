package temporal

import (
	"context"
	"errors"
	"fmt"
	"github.com/The-Vibe-Company/quivr/internal/connectors"
	"github.com/The-Vibe-Company/quivr/internal/logging"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/operations"
	"github.com/The-Vibe-Company/quivr/internal/processing"
	"github.com/stretchr/testify/mock"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

// dispatchStore records acknowledgements and can interrupt one after the
// durable workflow start. Queue ordering and leases are owned by PostgreSQL tests.
type dispatchStore struct {
	operations             []operations.Dispatch
	operationsAcknowledged []operations.Dispatch
	onClaim                func(context.Context)
	batch                  []content.Dispatch
	acknowledgementError   error
	killBeforeAcknowledge  bool
	acknowledged           []content.Dispatch
	feedback               []content.Dispatch
}

func (s *dispatchStore) ClaimIngestionBatches(ctx context.Context, _ int) ([]content.DispatchBatch, error) {
	if s.onClaim != nil {
		s.onClaim(ctx)
	}
	out := make([]content.DispatchBatch, len(s.batch))
	for i, d := range s.batch {
		out[i] = testDispatchBatch(d)
	}
	return out, nil
}

// errKilled models the process dying at the panic site: nothing after it runs.
var errKilled = errors.New("process killed")

func (s *dispatchStore) IngestionBatchDispatched(_ context.Context, id string) error {
	if s.killBeforeAcknowledge {
		s.killBeforeAcknowledge = false
		panic(errKilled)
	}
	if s.acknowledgementError != nil {
		err := s.acknowledgementError
		s.acknowledgementError = nil
		return err
	}
	for _, d := range s.batch {
		if testDispatchBatch(d).ID == id {
			s.acknowledged = append(s.acknowledged, d)
		}
	}
	return nil
}
func (s *dispatchStore) Progress(_ context.Context, org, id, state, code string) error {
	s.feedback = append(s.feedback, content.Dispatch{Organization: org, ReceiptID: id})
	return nil
}
func (s *dispatchStore) ClaimOperations(context.Context, int) ([]operations.Dispatch, error) {
	return s.operations, nil
}
func (s *dispatchStore) OperationDispatched(_ context.Context, d operations.Dispatch) error {
	if s.acknowledgementError != nil {
		err := s.acknowledgementError
		s.acknowledgementError = nil
		return err
	}
	s.operationsAcknowledged = append(s.operationsAcknowledged, d)
	return nil
}

// A restart after Temporal accepted a workflow but before PostgreSQL saw the
// acknowledgement must reuse that workflow, including when it already completed.
// The acknowledgement is either lost (the source records retry feedback) or the
// process is killed between the start and the acknowledgement (nothing runs).
func TestIngestionDispatchRestartAcknowledgesExistingWorkflow(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(map[bool]string{false: "acknowledgement_lost", true: "killed_before_acknowledgement"}[killed], func(t *testing.T) {
			ctx := telemetry.Extract(logging.WithRequestID(context.Background(), "caller-request-123"), http.Header{"Traceparent": []string{"00-11111111111111111111111111111111-2222222222222222-01"}})
			d := content.Dispatch{Organization: "org_a", ReceiptID: "receipt_1", TraceContext: telemetry.Encode(ctx)}
			propagated := mock.MatchedBy(func(ctx context.Context) bool {
				c := telemetry.Capture(ctx)
				return c.Traceparent == "00-11111111111111111111111111111111-2222222222222222-01" && c.RequestID == "caller-request-123"
			})
			store := &dispatchStore{batch: []content.Dispatch{d}, acknowledgementError: errors.New("connection lost after workflow start")}
			wantFeedback := 1
			if killed {
				store.acknowledgementError, store.killBeforeAcknowledge, wantFeedback = nil, true, 0
			}
			input := testDispatchBatch(d)
			tc := &mocks.Client{}
			options := mock.MatchedBy(func(o client.StartWorkflowOptions) bool {
				return o.ID == content.StableID("ingestion-batch-v1", d.Organization, d.ReceiptID) && o.WorkflowIDReusePolicy == enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE && o.TaskQueue == workqueue.TaskQueue(workqueue.Live)
			})
			tc.On("ExecuteWorkflow", propagated, options, ingestionBatchWorkflow, input).Return(nil, nil).Once()
			r := Runtime{Queues: workqueue.Config{Queues: []string{workqueue.Live}}, Client: tc, Store: store}
			func() {
				defer func() {
					if got := recover(); got != nil && (!killed || got != errKilled) {
						panic(got)
					}
				}()
				r.dispatchBatch(context.Background(), r.ingestionIntents(), 1)
			}()
			if len(store.acknowledged) != 0 || len(store.feedback) != wantFeedback {
				t.Fatalf("lost acknowledgement: ack=%v feedback=%v, want feedback %d", store.acknowledged, store.feedback, wantFeedback)
			}
			// Temporal rejects even a completed execution's ID. The stable batch ID
			// makes that rejection a successful durable dispatch, started only once.
			tc.On("ExecuteWorkflow", propagated, options, ingestionBatchWorkflow, input).Return(nil, &serviceerror.WorkflowExecutionAlreadyStarted{Message: "already completed"}).Once()
			restarted := Runtime{Client: tc, Store: store}
			restarted.dispatchBatch(context.Background(), restarted.ingestionIntents(), 1)
			if len(store.acknowledged) != 1 || store.acknowledged[0] != d || len(store.feedback) != wantFeedback {
				t.Fatalf("restart acknowledgement: got %v feedback=%v, want %v once", store.acknowledged, store.feedback, d)
			}
			tc.AssertExpectations(t)
		})
	}
}

// A failed workflow start must keep its intent, without holding up other
// receipts in the batch. An expired attempt leaves the rest to lease recovery.
func TestIngestionDispatchFailureKeepsUnstartedWorkRecoverable(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "unavailable", true: "deadline"}[stop], func(t *testing.T) {
			first := content.Dispatch{Organization: "org_a", ReceiptID: "first"}
			second := content.Dispatch{Organization: "org_a", ReceiptID: "second"}
			store := &dispatchStore{batch: []content.Dispatch{first, second}}
			tc := &mocks.Client{}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tc.On("ExecuteWorkflow", mock.Anything, mock.Anything, ingestionBatchWorkflow, testDispatchBatch(first)).Return(nil, errors.New("start unavailable")).Run(func(mock.Arguments) {
				if stop {
					cancel()
				}
			}).Once()
			if !stop {
				tc.On("ExecuteWorkflow", mock.Anything, mock.Anything, ingestionBatchWorkflow, testDispatchBatch(second)).Return(nil, nil).Once()
			}
			r := Runtime{Queues: workqueue.Config{Queues: []string{workqueue.Live}}, Client: tc, Store: store}
			r.dispatchBatch(ctx, r.ingestionIntents(), 1)
			want := 0
			if !stop {
				want = 1
			}
			if len(store.acknowledged) != want || (want == 1 && store.acknowledged[0] != second) {
				t.Fatalf("acknowledged %v, want only successfully started work", store.acknowledged)
			}
			tc.AssertExpectations(t)
		})
	}
}

type schedulerFake struct {
	runs     []connectors.ConnectorRun
	released []connectors.ConnectorRun
	claim    func(context.Context)
}

func (s *schedulerFake) ClaimConnectorRuns(ctx context.Context, _ time.Duration, _ int) ([]connectors.ConnectorRun, error) {
	if s.claim != nil {
		s.claim(ctx)
	}
	return s.runs, ctx.Err()
}
func (s *schedulerFake) ReleaseConnectorRun(_ context.Context, r connectors.ConnectorRun) error {
	s.released = append(s.released, r)
	return nil
}

func TestBackgroundDispatchKeepsLegacyOperationIdentities(t *testing.T) {
	for _, kind := range []string{operations.KindProjectionRebuild, operations.KindBackfill, operations.KindQuarantineReprocess} {
		t.Run(kind, func(t *testing.T) {
			d := operations.Dispatch{Organization: "org_a", OperationID: "operation_1", Kind: kind}
			store := &dispatchStore{operations: []operations.Dispatch{d}, acknowledgementError: errors.New("acknowledgement lost")}
			tc := &mocks.Client{}
			wantID, name, queue := "", rebuildWorkflowName, "quivr-bulk-v1"
			switch kind {
			case operations.KindProjectionRebuild:
				wantID = "projection-rebuild-v1_a9ee87bc3d2099318ff511e1fd4eb6e347ee25f5fea95a71b325c37374b457f9"
			case operations.KindBackfill:
				name = backfillWorkflowName
				wantID = "backfill-v1_a9ee87bc3d2099318ff511e1fd4eb6e347ee25f5fea95a71b325c37374b457f9"
			case operations.KindQuarantineReprocess:
				name = reprocessWorkflowName
				wantID = "quarantine-reprocess-v1_a9ee87bc3d2099318ff511e1fd4eb6e347ee25f5fea95a71b325c37374b457f9"
			}
			options := mock.MatchedBy(func(o client.StartWorkflowOptions) bool {
				return o.ID == wantID && o.TaskQueue == queue && o.WorkflowIDReusePolicy == enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
			})
			in := RebuildInput{Organization: d.Organization, OperationID: d.OperationID}
			tc.On("ExecuteWorkflow", mock.Anything, options, name, in).Return(nil, nil).Once()
			r := Runtime{Queues: workqueue.Config{Queues: []string{workqueue.Live}}, Client: tc, Store: store}
			r.dispatchBatch(context.Background(), r.operationIntents(), 1)
			if len(store.operationsAcknowledged) != 0 {
				t.Fatal("lost acknowledgement was recorded")
			}
			tc.On("ExecuteWorkflow", mock.Anything, options, name, in).Return(nil, &serviceerror.WorkflowExecutionAlreadyStarted{Message: "completed"}).Once()
			restarted := Runtime{Client: tc, Store: store}
			restarted.dispatchBatch(context.Background(), restarted.operationIntents(), 1)
			if len(store.operationsAcknowledged) != 1 || store.operationsAcknowledged[0] != d {
				t.Fatalf("acknowledged %+v", store.operationsAcknowledged)
			}
			tc.AssertExpectations(t)
		})
	}
}

func TestConnectorDispatchRetriesFailedStartsUnderTheSameRun(t *testing.T) {
	run := connectors.ConnectorRun{Organization: "org_a", ConnectorID: "connector_1", Run: 7, WorkQueue: workqueue.Bulk}
	s := &schedulerFake{runs: []connectors.ConnectorRun{run}}
	tc := &mocks.Client{}
	options := mock.MatchedBy(func(o client.StartWorkflowOptions) bool {
		return o.ID == "connector:org_a:connector_1:7" && o.TaskQueue == "quivr-connectors-v1" && o.WorkflowIDReusePolicy == enumspb.WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY
	})
	in := AcquireInput{Organization: run.Organization, ConnectorID: run.ConnectorID, Run: run.Run, WorkQueue: run.WorkQueue}
	tc.On("ExecuteWorkflow", mock.Anything, options, acquireWorkflow, in).Return(nil, errors.New("start unavailable")).Once()
	r := Runtime{Client: tc, Connectors: &Connectors{Scheduler: s}}
	r.dispatchBatch(context.Background(), r.connectorIntents(), 1)
	if len(s.released) != 1 || s.released[0] != run {
		t.Fatalf("released %+v", s.released)
	}
	tc.On("ExecuteWorkflow", mock.Anything, options, acquireWorkflow, in).Return(nil, nil).Once()
	r.dispatchBatch(context.Background(), r.connectorIntents(), 1)
	tc.On("ExecuteWorkflow", mock.Anything, options, acquireWorkflow, in).Return(nil, &serviceerror.WorkflowExecutionAlreadyStarted{Message: "active or completed"}).Once()
	r.dispatchBatch(context.Background(), r.connectorIntents(), 1)
	if len(s.released) != 1 {
		t.Fatal("released an accepted/duplicate workflow run")
	}
	tc.AssertExpectations(t)
}

func TestBackgroundDispatcherDoesNotBlockReceiptsBehindConnectors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	blocked := make(chan struct{})
	s := &schedulerFake{claim: func(ctx context.Context) { close(blocked); <-ctx.Done() }}
	receipt := content.Dispatch{Organization: "org_a", ReceiptID: "receipt_1"}
	store := &dispatchStore{batch: []content.Dispatch{receipt}, onClaim: func(ctx context.Context) {
		select {
		case <-blocked:
		case <-ctx.Done():
		}
	}}
	tc := &mocks.Client{}
	tc.On("ExecuteWorkflow", mock.Anything, mock.Anything, ingestionBatchWorkflow, testDispatchBatch(receipt)).Return(nil, nil).Run(func(mock.Arguments) { cancel() }).Once()
	r := Runtime{Queues: workqueue.Config{Queues: []string{workqueue.Live}}, Client: tc, Store: store, Connectors: &Connectors{Scheduler: s}}
	done := make(chan struct{})
	go func() { r.dispatch(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stalled source blocked receipt dispatch or shutdown")
	}
	if len(store.acknowledged) != 1 {
		t.Fatalf("acknowledged %+v, want receipt despite stalled connector source", store.acknowledged)
	}
	tc.AssertExpectations(t)
}

// A burst fills the receipt start slots while each accepted start is blocked.
// No receipt beyond the bound may start, and all work must be acknowledged
// before shutdown. Dependency channels control progress without clock waits.
func TestReceiptDispatchStartsABoundedBurst(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	starts := make(chan struct{}, 32)
	release := make(chan struct{})
	acks := make(chan struct{}, 32)
	var active, peak atomic.Int32
	store := &burstDispatchStore{acks: acks}
	tc := &burstStartClient{start: func(ctx context.Context) error {
		n := active.Add(1)
		defer active.Add(-1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		starts <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	r := Runtime{Queues: workqueue.Config{Queues: []string{workqueue.Live}}, Client: tc, Store: store}
	done := make(chan struct{})
	go func() { r.dispatch(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for i := 0; i < 8; i++ {
		select {
		case <-starts:
		case <-time.After(time.Second):
			t.Fatalf("only %d starts ran while peers were blocked; want 8 receipt start slots", i)
		}
	}
	select {
	case <-starts:
		t.Fatal("receipt dispatch exceeded 8 in-flight starts")
	default:
	}
	close(release)
	for i := 0; i < 32; i++ {
		select {
		case <-acks:
		case <-time.After(time.Second):
			t.Fatalf("acknowledged %d/32 burst receipts", i)
		}
	}
	if n := peak.Load(); n != 8 {
		t.Fatalf("peak starts %d, want bounded capacity 8", n)
	}
}

type burstStartClient struct {
	client.Client
	start func(context.Context) error
}

func (c *burstStartClient) ExecuteWorkflow(ctx context.Context, _ client.StartWorkflowOptions, _ interface{}, _ ...interface{}) (client.WorkflowRun, error) {
	return nil, c.start(ctx)
}

type burstDispatchStore struct {
	dispatchStore
	claimed atomic.Bool
	acks    chan struct{}
}

func (s *burstDispatchStore) ClaimIngestionBatches(context.Context, int) ([]content.DispatchBatch, error) {
	if s.claimed.Swap(true) {
		return nil, nil
	}
	out := make([]content.DispatchBatch, 32)
	for i := range out {
		out[i] = testDispatchBatch(content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)})
	}
	return out, nil
}

func (s *burstDispatchStore) IngestionBatchDispatched(context.Context, string) error {
	s.acks <- struct{}{}
	return nil
}

func testDispatchBatch(d content.Dispatch) content.DispatchBatch {
	return content.DispatchBatch{ID: content.StableID("ingestion-batch-v1", d.Organization, d.ReceiptID), WorkQueue: workqueue.Live, Receipts: []content.Dispatch{d}}
}

// The dispatcher owns start routing and workflow identity: each job starts on
// its class's queue, and a lost acknowledgement retains the same workflow ID
// and payload.
type servingDispatchStore struct {
	processing.ServingProjectionStore
	job          content.IngestionEvaluation
	acknowledged int
}

func (s *servingDispatchStore) ClaimServingProjections(context.Context, int) ([]content.IngestionEvaluation, error) {
	return []content.IngestionEvaluation{s.job}, nil
}
func (s *servingDispatchStore) ServingProjectionDispatched(context.Context, content.IngestionEvaluation) error {
	s.acknowledged++
	return nil
}
func TestServingDispatchRoutesJobsToTheirQueueAndPreservesIdentity(t *testing.T) {
	for _, class := range []string{"live", "bulk"} {
		t.Run("class_"+class, func(t *testing.T) {
			store := &servingDispatchStore{job: content.IngestionEvaluation{Organization: "org", ID: "job", WorkQueue: class}}
			queue := "quivr-live-v1"
			if class == "bulk" {
				queue = "quivr-bulk-v1"
			}
			c := &mocks.Client{}
			options := mock.MatchedBy(func(o client.StartWorkflowOptions) bool {
				return o.ID == content.StableID("serving-projection-workflow", "org", "job") && o.TaskQueue == queue && o.WorkflowIDReusePolicy == enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
			})
			c.On("ExecuteWorkflow", mock.Anything, options, "publish-serving-projection-v0", Input{Organization: "org", ReceiptID: "job"}).Return(nil, &serviceerror.WorkflowExecutionAlreadyStarted{}).Once()
			runtime := Runtime{Client: c, Evaluation: &processing.Evaluator{Serving: store}}
			runtime.dispatchBatch(context.Background(), runtime.servingProjectionIntents(), 1)
			if store.acknowledged != 1 {
				t.Fatalf("existing serving workflow acknowledgement=%d, want1", store.acknowledged)
			}
			c.AssertExpectations(t)
		})
	}
}

// fakeIntent settles against counters; startErr fails its workflow start.
type fakeIntent struct {
	startErr error
	acked    *atomic.Int32
}

func (i fakeIntent) Start() (client.StartWorkflowOptions, string, interface{}) {
	return client.StartWorkflowOptions{ID: "w"}, "wf", i.startErr
}
func (i fakeIntent) Complete(context.Context) error              { i.acked.Add(1); return nil }
func (i fakeIntent) Retry(context.Context) error                 { return nil }
func (i fakeIntent) Context(ctx context.Context) context.Context { return ctx }

// A claim that fills its batch and settles every start claims again at once;
// a partial batch or a failed start waits for the next period. The period is
// an hour, so any claim after the drain would be a wall-clock poll.
func TestDispatchDrainsFullBatchesWithoutWaitingForTheTicker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		claims [][]error // start error per intent, per claim
		want   int32
	}{
		{"full batches drain until a partial batch", [][]error{make([]error, 4), make([]error, 4), make([]error, 1), make([]error, 4)}, 3},
		{"a failed start waits for the ticker", [][]error{{nil, nil, errors.New("temporal unavailable"), nil}, make([]error, 4)}, 1},
		{"an empty claim waits for the ticker", [][]error{{}, make([]error, 4)}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var claims, acked atomic.Int32
			waited := make(chan struct{})
			source := batchSource{limit: 4, intentSource: func(context.Context) ([]Intent, error) {
				n := claims.Add(1)
				if n == tc.want {
					defer close(waited)
				}
				if int(n) > len(tc.claims) {
					return nil, nil
				}
				var out []Intent
				for _, err := range tc.claims[n-1] {
					out = append(out, fakeIntent{startErr: err, acked: &acked})
				}
				return out, nil
			}}
			r := Runtime{Client: &intentStartClient{}}
			done := make(chan struct{})
			go func() { r.pollIntents(ctx, time.Hour, source, 2); close(done) }()
			select {
			case <-waited:
			case <-time.After(5 * time.Second):
				t.Fatalf("claimed %d times, want %d without the ticker", claims.Load(), tc.want)
			}
			// The lane is now parked on the hour ticker; shutdown must end it.
			cancel()
			<-done
			if got := claims.Load(); got != tc.want {
				t.Fatalf("claimed %d times, want %d", got, tc.want)
			}
		})
	}
}

// intentStartClient fails a start whose input is an error.
type intentStartClient struct{ client.Client }

func (intentStartClient) ExecuteWorkflow(_ context.Context, _ client.StartWorkflowOptions, _ interface{}, args ...interface{}) (client.WorkflowRun, error) {
	if err, _ := args[0].(error); err != nil {
		return nil, err
	}
	return nil, nil
}

// One full dispatch lane with a backlog: the ticker-paced loop claims once per
// period while the draining loop claims back to back.
func BenchmarkDispatchBacklogDrain(b *testing.B) {
	var acked atomic.Int32
	batch := make([]Intent, ingestionDispatchBatch)
	for i := range batch {
		batch[i] = fakeIntent{acked: &acked}
	}
	r := Runtime{Client: &intentStartClient{}}
	source := batchSource{limit: ingestionDispatchBatch, intentSource: func(context.Context) ([]Intent, error) { return batch, nil }}
	b.ResetTimer()
	for b.Loop() {
		// 32 full batches: the previous loop slept 200ms between each.
		for range 32 {
			if !r.dispatchBatch(context.Background(), source, ingestionStartConcurrency) {
				b.Fatal("full batch not reported")
			}
		}
	}
	b.ReportMetric(float64(32*ingestionDispatchBatch)*float64(b.N)/b.Elapsed().Seconds(), "starts/s")
	b.ReportMetric(float64(32*ingestionDispatchBatch)/(32*0.2), "ticker-paced-starts/s")
}

// laneJobs fakes one claim of jobs for the connector, evaluation and
// serving-projection sources; with repeat unset, later claims are empty.
// Settlement is recorded concurrently, as parallel starts settle it.
type laneJobs struct {
	jobs                  int
	repeat                bool
	claimed               atomic.Bool
	acks                  chan string
	mu                    sync.Mutex
	released              []int64
	refusedRelease, ackOK atomic.Int32
}

func (l *laneJobs) claim() int {
	if l.claimed.Swap(true) && !l.repeat {
		return 0
	}
	return l.jobs
}

func (l *laneJobs) ack(id string) error {
	l.ackOK.Add(1)
	if l.acks != nil {
		l.acks <- id
	}
	return nil
}

func (l *laneJobs) evaluations() []content.IngestionEvaluation {
	out := make([]content.IngestionEvaluation, l.claim())
	for i := range out {
		out[i] = content.IngestionEvaluation{Organization: "org_a", ID: fmt.Sprint("job_", i), WorkQueue: workqueue.Live}
	}
	return out
}

type laneScheduler struct{ *laneJobs }

func (s laneScheduler) ClaimConnectorRuns(context.Context, time.Duration, int) ([]connectors.ConnectorRun, error) {
	out := make([]connectors.ConnectorRun, s.claim())
	for i := range out {
		out[i] = connectors.ConnectorRun{Organization: "org_a", ConnectorID: "connector_1", Run: int64(i + 1), WorkQueue: workqueue.Live}
	}
	return out, nil
}

// ReleaseConnectorRun refuses an expired context, as PostgreSQL would.
func (s laneScheduler) ReleaseConnectorRun(ctx context.Context, r connectors.ConnectorRun) error {
	if ctx.Err() != nil {
		s.refusedRelease.Add(1)
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = append(s.released, r.Run)
	return nil
}

type laneEvaluations struct {
	processing.EvaluationStore
	*laneJobs
}

func (s laneEvaluations) ClaimIngestionEvaluations(context.Context, int) ([]content.IngestionEvaluation, error) {
	return s.evaluations(), nil
}
func (s laneEvaluations) IngestionEvaluationDispatched(_ context.Context, j content.IngestionEvaluation) error {
	return s.ack(j.ID)
}

type laneServing struct {
	processing.ServingProjectionStore
	*laneJobs
}

func (s laneServing) ClaimServingProjections(context.Context, int) ([]content.IngestionEvaluation, error) {
	return s.evaluations(), nil
}
func (s laneServing) ServingProjectionDispatched(_ context.Context, j content.IngestionEvaluation) error {
	return s.ack(j.ID)
}

// laneStartClient runs start for every workflow start and records each
// accepted workflow ID once.
type laneStartClient struct {
	client.Client
	start   func(context.Context, client.StartWorkflowOptions) error
	mu      sync.Mutex
	started map[string]int
}

func (c *laneStartClient) ExecuteWorkflow(ctx context.Context, o client.StartWorkflowOptions, _ interface{}, _ ...interface{}) (client.WorkflowRun, error) {
	c.mu.Lock()
	if c.started == nil {
		c.started = map[string]int{}
	}
	c.started[o.ID]++
	c.mu.Unlock()
	return nil, c.start(ctx, o)
}

type backgroundLane struct {
	name   string
	jobs   int
	wire   func(*Runtime, *laneJobs)
	source func(*Runtime) IntentSource
	ids    func(int) string
}

var backgroundLanes = []backgroundLane{
	{"connector", 20,
		func(r *Runtime, l *laneJobs) { r.Connectors = &Connectors{Scheduler: laneScheduler{l}} },
		func(r *Runtime) IntentSource { return r.connectorIntents(workqueue.Live) },
		func(i int) string { return fmt.Sprintf("connector:org_a:connector_1:%d", i+1) }},
	{"evaluation", 32,
		func(r *Runtime, l *laneJobs) {
			r.Evaluation = &processing.Evaluator{Store: laneEvaluations{laneJobs: l}}
		},
		func(r *Runtime) IntentSource { return r.ingestionEvaluationIntents(workqueue.Live) },
		func(i int) string {
			return content.StableID("ingestion-evaluation-workflow", "org_a", fmt.Sprint("job_", i))
		}},
	{"serving_projection", 32,
		func(r *Runtime, l *laneJobs) {
			r.Evaluation = &processing.Evaluator{Store: laneEvaluations{laneJobs: &laneJobs{}}, Serving: laneServing{laneJobs: l}}
		},
		func(r *Runtime) IntentSource { return r.servingProjectionIntents(workqueue.Live) },
		func(i int) string {
			return content.StableID("serving-projection-workflow", "org_a", fmt.Sprint("job_", i))
		}},
}

// Each background lane, as wired by the dispatcher, fills exactly its start
// slots while starts are blocked, then starts every claimed job once under its
// stable workflow ID and settles it. Channels gate progress, not the clock.
func TestBackgroundLanesStartABoundedBurst(t *testing.T) {
	for _, lane := range backgroundLanes {
		t.Run(lane.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			starts := make(chan struct{}, lane.jobs)
			release := make(chan struct{})
			var active, peak atomic.Int32
			tc := &laneStartClient{start: func(ctx context.Context, _ client.StartWorkflowOptions) error {
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				starts <- struct{}{}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}
			jobs := &laneJobs{jobs: lane.jobs, acks: make(chan string, lane.jobs)}
			r := Runtime{Queues: workqueue.Config{Queues: []string{workqueue.Live}}, Client: tc, Store: &dispatchStore{}}
			lane.wire(&r, jobs)
			done := make(chan struct{})
			go func() { r.dispatch(ctx); close(done) }()
			defer func() { cancel(); <-done }()
			for i := 0; i < backgroundStartConcurrency; i++ {
				select {
				case <-starts:
				case <-time.After(5 * time.Second):
					t.Fatalf("only %d starts ran while peers were blocked; want %d", i, backgroundStartConcurrency)
				}
			}
			select {
			case <-starts:
				t.Fatalf("lane exceeded %d in-flight starts", backgroundStartConcurrency)
			default:
			}
			close(release)
			for i := backgroundStartConcurrency; i < lane.jobs; i++ {
				select {
				case <-starts:
				case <-time.After(5 * time.Second):
					t.Fatalf("started %d/%d jobs", i, lane.jobs)
				}
			}
			if lane.name != "connector" { // Run completion settles connector runs.
				for i := 0; i < lane.jobs; i++ {
					select {
					case <-jobs.acks:
					case <-time.After(5 * time.Second):
						t.Fatalf("acknowledged %d/%d jobs", i, lane.jobs)
					}
				}
			}
			cancel()
			<-done
			if n := peak.Load(); n != backgroundStartConcurrency {
				t.Fatalf("peak starts %d, want bounded capacity %d", n, backgroundStartConcurrency)
			}
			if len(tc.started) != lane.jobs {
				t.Fatalf("started %d workflow IDs, want %d", len(tc.started), lane.jobs)
			}
			for i := 0; i < lane.jobs; i++ {
				if n := tc.started[lane.ids(i)]; n != 1 {
					t.Fatalf("workflow %s started %d times, want once under its stable ID", lane.ids(i), n)
				}
			}
			if len(jobs.released) != 0 {
				t.Fatalf("released accepted runs %v", jobs.released)
			}
		})
	}
}

// Parallel starts settle each run by its own outcome: only failed starts are
// released for retry, accepted and duplicate starts are not, and an expired
// attempt stops new starts, releases the in-flight ones on a live context and
// leaves every unstarted run leased for recovery.
func TestConnectorParallelDispatchSettlesEachRunByItsOutcome(t *testing.T) {
	t.Run("mixed_outcomes", func(t *testing.T) {
		jobs := &laneJobs{jobs: 20}
		tc := &laneStartClient{start: func(_ context.Context, o client.StartWorkflowOptions) error {
			var run int
			fmt.Sscanf(o.ID, "connector:org_a:connector_1:%d", &run)
			switch run % 3 {
			case 0:
				return errors.New("start unavailable")
			case 1:
				return &serviceerror.WorkflowExecutionAlreadyStarted{Message: "active or completed"}
			}
			return nil
		}}
		r := Runtime{Client: tc, Connectors: &Connectors{Scheduler: laneScheduler{jobs}}}
		if r.dispatchBatch(context.Background(), r.connectorIntents(), backgroundStartConcurrency) {
			t.Fatal("unlimited source reported a full batch")
		}
		var want []int64
		for run := int64(1); run <= 20; run++ {
			if run%3 == 0 {
				want = append(want, run)
			}
		}
		slices.Sort(jobs.released)
		if !slices.Equal(jobs.released, want) {
			t.Fatalf("released %v, want exactly the failed starts %v", jobs.released, want)
		}
		if len(tc.started) != 20 {
			t.Fatalf("started %d runs, want 20", len(tc.started))
		}
	})
	t.Run("attempt_expired", func(t *testing.T) {
		jobs := &laneJobs{jobs: 20}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		inFlight := make(chan struct{}, 20)
		tc := &laneStartClient{start: func(ctx context.Context, _ client.StartWorkflowOptions) error {
			inFlight <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}}
		r := Runtime{Client: tc, Connectors: &Connectors{Scheduler: laneScheduler{jobs}}}
		go func() {
			for range backgroundStartConcurrency {
				<-inFlight
			}
			cancel()
		}()
		if r.dispatchBatch(ctx, r.connectorIntents(), backgroundStartConcurrency) {
			t.Fatal("expired attempt reported a full batch")
		}
		if len(tc.started) != backgroundStartConcurrency {
			t.Fatalf("started %d runs after expiry, want only the %d in flight", len(tc.started), backgroundStartConcurrency)
		}
		if len(jobs.released) != backgroundStartConcurrency || jobs.refusedRelease.Load() != 0 {
			t.Fatalf("released %v (refused %d), want each in-flight run released on a live context", jobs.released, jobs.refusedRelease.Load())
		}
	})
}

// One claim per background lane against a start that costs a Temporal RPC
// round trip. before is the former one-start-at-a-time lane; after is the
// bounded-parallel lane.
func BenchmarkBackgroundLaneDispatch(b *testing.B) {
	const startRPC = time.Millisecond
	for _, lane := range backgroundLanes {
		for _, mode := range []struct {
			name   string
			starts int
		}{{"before", 1}, {"after", backgroundStartConcurrency}} {
			b.Run(lane.name+"/"+mode.name, func(b *testing.B) {
				jobs := &laneJobs{jobs: lane.jobs, repeat: true}
				r := Runtime{Client: &laneStartClient{start: func(context.Context, client.StartWorkflowOptions) error {
					time.Sleep(startRPC)
					return nil
				}}}
				lane.wire(&r, jobs)
				source := lane.source(&r)
				for b.Loop() {
					r.dispatchBatch(context.Background(), source, mode.starts)
				}
				b.ReportMetric(float64(lane.jobs)*float64(b.N)/b.Elapsed().Seconds(), "starts/s")
			})
		}
	}
}
