package temporal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/logging"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	sdklog "go.temporal.io/sdk/log"
	sdktemporal "go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"net/http"
)

// The activity boundary owns bounded receipt execution, retry checkpoints and
// plan lifetime. Successful siblings release after durable partial completion;
// unfinished receipts and failed pin releases retry independently. Live
// batches, the class of direct submissions, share the ready-commit scope.
func TestIngestionBatchBoundsWorkAndRetriesOnlyUnfinishedReceipts(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	steps := &batchSteps{started: make(chan struct{}, 32), release: make(chan struct{}), runs: map[string]int{}, enriched: map[string]int{}, parents: map[string]string{}}
	pins := &batchPins{steps: steps, held: map[string]bool{}, released: map[string]int{}}
	registerIngestionBatches(env, steps, pins)
	in := content.DispatchBatch{ID: "batch", WorkQueue: workqueue.Live}
	for i := 0; i < 32; i++ {
		parent := telemetry.Extract(logging.WithRequestID(context.Background(), fmt.Sprint(i)), http.Header{"Traceparent": {fmt.Sprintf("00-%032x-2222222222222222-01", i+1)}})
		in.Receipts = append(in.Receipts, content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i), TraceContext: telemetry.Encode(parent)})
	}
	finished := make(chan struct{})
	go func() { defer close(finished); env.ExecuteWorkflow(ingestionBatchWorkflow, in) }()
	for i := 0; i < 16; i++ {
		select {
		case <-steps.started:
		case <-time.After(time.Second):
			close(steps.release)
			<-finished
			t.Fatalf("only %d of sixteen receipt slots ran", i)
		}
	}
	select {
	case <-steps.started:
		t.Error("more than sixteen receipts ran while slots were occupied")
	default:
	}
	close(steps.release)
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("workflow did not finish after dependency release")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatal(err)
	}
	if peak := steps.peak.Load(); peak != 16 {
		t.Fatalf("peak receipt concurrency %d, want 16", peak)
	}
	for i := 0; i < 32; i++ {
		if got := steps.parents[fmt.Sprint(i)]; got != fmt.Sprint(i) {
			t.Fatalf("receipt %d lost its caller context: %q", i, got)
		}
		if !steps.scoped[fmt.Sprint(i)] {
			t.Fatalf("receipt %d lost the batch commit scope while restoring its trace and pin", i)
		}
		want := 1
		if i == 0 || i == 1 {
			want = 2
		}
		if got := steps.runs[fmt.Sprint(i)]; got != want {
			t.Fatalf("receipt %d processed %d times, want %d (normalization or unfinished retry)", i, got, want)
		}
		if got := steps.enriched[fmt.Sprint(i)]; got != 1 {
			t.Fatalf("receipt %d enriched successfully %d times, want 1", i, got)
		}
		wantReleases := 1
		if i == 1 {
			wantReleases = 2 // its completed-subset release failed once
		}
		if got := pins.released[fmt.Sprint(i)]; got != wantReleases {
			t.Fatalf("receipt %d release attempts %d, want %d", i, got, wantReleases)
		}
	}
	if len(pins.early) != 0 {
		t.Fatalf("pins released before every receipt enriched: %v", pins.early)
	}
	if len(pins.held) != 0 {
		t.Fatalf("pins still held after workflow completion: %v", pins.held)
	}
	if !pins.failed {
		t.Fatal("release retry was not exercised")
	}
	t.Run("poisoned receipt retains only its own pin", func(t *testing.T) {
		var suite testsuite.WorkflowTestSuite
		env := suite.NewTestWorkflowEnvironment()
		unblocked := make(chan struct{})
		close(unblocked)
		steps := &batchSteps{started: make(chan struct{}, 32), release: unblocked, runs: map[string]int{}, enriched: map[string]int{}, parents: map[string]string{}, poison: true, failed: true}
		pins := &batchPins{steps: steps, held: map[string]bool{}, released: map[string]int{}, failed: true}
		registerIngestionBatches(env, steps, pins)
		observed := false
		env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, args converter.EncodedValues) {
			if info.ActivityType.Name != ingestionBatchActivity {
				return
			}
			var input content.DispatchBatch
			if err := args.Get(&input); err != nil {
				t.Fatal(err)
			}
			if info.Attempt == 1 && len(input.Receipts) == 32 {
				return
			}
			observed = true
			pins.mu.Lock()
			if len(pins.held) != 1 || !pins.held["0"] || len(pins.released) != 31 || len(pins.early) != 0 {
				t.Errorf("poison retry retained completed siblings: held=%v released=%v early=%v", pins.held, pins.released, pins.early)
			}
			pins.mu.Unlock()
			env.CancelWorkflow()
		})
		env.ExecuteWorkflow(ingestionBatchWorkflow, in)
		if !observed || !sdktemporal.IsCanceledError(env.GetWorkflowError()) {
			t.Fatalf("pending poison retry observation=%v workflow=%v", observed, env.GetWorkflowError())
		}
	})
}

func TestBatchNormalizationRoundCapIsNonRetryable(t *testing.T) {
	release := make(chan struct{})
	close(release)
	steps := &batchSteps{release: release, runs: map[string]int{}, parents: map[string]string{}, poison: true}
	pins := &batchPins{steps: steps, held: map[string]bool{}}
	err := processReceipt(t.Context(), steps, pins, content.Dispatch{Organization: "org", ReceiptID: "0"}, receiptLanes{}, nil)
	var appErr *sdktemporal.ApplicationError
	if !errors.As(err, &appErr) || appErr.Type() != "NormalizationRoundsExceeded" || !appErr.NonRetryable() {
		t.Fatalf("round cap returned %v, want a non-retryable NormalizationRoundsExceeded", err)
	}
	if got := steps.runs["0"]; got != maxNormalizationRounds+1 {
		t.Fatalf("ran %d materialization attempts, want %d", got, maxNormalizationRounds+1)
	}
}

func TestIngestionBatchPinsOnlyPendingReceiptsAfterHeartbeat(t *testing.T) {
	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestActivityEnvironment()
	env.SetHeartbeatDetails([]int{0, 2})
	pins := &checkpointBatchPins{}
	steps := &checkpointBatchSteps{}
	registerIngestionBatches(activityOnlyRegistry{activities: env}, steps, pins)
	in := content.DispatchBatch{ID: "batch", Receipts: []content.Dispatch{
		{Organization: "org_a", ReceiptID: "done_1"},
		{Organization: "org_a", ReceiptID: "pending_1"},
		{Organization: "org_b", ReceiptID: "done_2"},
		{Organization: "org_b", ReceiptID: "pending_2"},
	}}
	result, err := env.ExecuteActivity(ingestionBatchActivity, in)
	if err != nil {
		t.Fatal(err)
	}
	var outcome ingestionBatchResult
	if err := result.Get(&outcome); err != nil || len(outcome.Remaining) > 0 {
		t.Fatalf("batch result %+v, err %v", outcome, err)
	}
	want := []WorkRef{{Organization: "org_a", ID: "pending_1"}, {Organization: "org_b", ID: "pending_2"}}
	if pins.calls != 1 || !slices.Equal(pins.work, want) || steps.enriched.Load() != int32(len(want)) {
		t.Fatalf("pin calls=%d work=%v, enriched=%d, want 1 call for %v and 2 enrichments", pins.calls, pins.work, steps.enriched.Load(), want)
	}
}

type activityOnlyRegistry struct {
	worker.Registry
	activities interface {
		RegisterActivityWithOptions(interface{}, activity.RegisterOptions)
	}
}

func (r activityOnlyRegistry) RegisterActivityWithOptions(fn interface{}, opts activity.RegisterOptions) {
	r.activities.RegisterActivityWithOptions(fn, opts)
}

func (activityOnlyRegistry) RegisterWorkflowWithOptions(interface{}, workflow.RegisterOptions) {}

type checkpointBatchPins struct {
	unpinned
	calls int
	work  []WorkRef
}

type checkpointBatchPinKey struct{}

func (*checkpointBatchPins) Pin(ctx context.Context, _, _, id string) (context.Context, error) {
	return ctx, fmt.Errorf("unexpected single pin for %s", id)
}

func (p *checkpointBatchPins) PinAll(_ context.Context, kind string, work []WorkRef) ([]WorkPin, error) {
	if kind != workIngestion {
		return nil, fmt.Errorf("unexpected batch pin kind %s", kind)
	}
	p.calls++
	p.work = work
	pins := make([]WorkPin, len(work))
	for i, ref := range work {
		pins[i] = func(ctx context.Context) (context.Context, error) {
			return context.WithValue(ctx, checkpointBatchPinKey{}, ref), nil
		}
	}
	return pins, nil
}

type checkpointBatchSteps struct {
	enriched atomic.Int32
}

func (*checkpointBatchSteps) Run(context.Context, string, string) error { return nil }

func (*checkpointBatchSteps) Normalize(context.Context, string, string) error { return nil }

func (s *checkpointBatchSteps) Enrich(ctx context.Context, org, id string) error {
	if got, _ := ctx.Value(checkpointBatchPinKey{}).(WorkRef); got != (WorkRef{Organization: org, ID: id}) {
		return fmt.Errorf("receipt %s/%s got pin %v", org, id, got)
	}
	s.enriched.Add(1)
	return nil
}

type batchSteps struct {
	started      chan struct{}
	release      chan struct{}
	active, peak atomic.Int32
	mu           sync.Mutex
	runs         map[string]int
	parents      map[string]string
	enriched     map[string]int
	normalized   bool
	failed       bool
	poison       bool
	scoped       map[string]bool
}

type batchScopeKey struct{}

func (s *batchSteps) BeginIngestionBatch(ctx context.Context) (context.Context, func()) {
	return context.WithValue(ctx, batchScopeKey{}, s), func() {}
}

func (s *batchSteps) Run(ctx context.Context, _, id string) error {
	n := s.active.Add(1)
	defer s.active.Add(-1)
	for old := s.peak.Load(); n > old && !s.peak.CompareAndSwap(old, n); old = s.peak.Load() {
	}
	select {
	case s.started <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[id]++
	s.parents[id] = logging.RequestID(ctx)
	if s.scoped == nil {
		s.scoped = map[string]bool{}
	}
	s.scoped[id] = ctx.Value(batchScopeKey{}) == s
	if id == "0" && (s.poison || !s.normalized) {
		return content.ErrNormalizationPending
	}
	return nil
}
func (s *batchSteps) Normalize(context.Context, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.normalized = true
	return nil
}
func (s *batchSteps) Enrich(_ context.Context, _, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "1" && !s.failed {
		s.failed = true
		return errors.New("transient vector write failure")
	}
	s.enriched[id]++
	return nil
}

// batchPins records the orchestration boundary, including a failed release
// after the first pin was released, so its retry must be idempotent.
type batchPins struct {
	steps    *batchSteps
	mu       sync.Mutex
	held     map[string]bool
	released map[string]int
	early    []string
	failed   bool
}

func (p *batchPins) Pin(ctx context.Context, _, _, id string) (context.Context, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held[id] = true
	return ctx, nil
}

func (p *batchPins) Release(_ context.Context, _, _, id string) error {
	p.steps.mu.Lock()
	completed := p.steps.enriched[id]
	p.steps.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.released[id]++
	if completed == 0 {
		p.early = append(p.early, id)
	}
	if id == "1" && !p.failed {
		p.failed = true
		return errors.New("transient plan release failure")
	}
	delete(p.held, id)
	return nil
}

const stageRunLatency = 10 * time.Millisecond

// Stage-2 enrichment is a hundred times slower than Stage-1 processing.
const stageEnrichLatency = 100 * stageRunLatency

// Stage 1 must keep admitting receipts while Stage 2 cannot finish.
func TestStage1NotBlockedByStage2(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const receipts = 64
		var suite testsuite.WorkflowTestSuite
		suite.SetLogger(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
		env := suite.NewTestWorkflowEnvironment()
		enrichment := &heldEnrichment{
			stageSteps: &stageSteps{enriched: map[string]bool{}, released: map[string]bool{}},
			started:    make(chan struct{}),
			release:    make(chan struct{}),
			ready:      make(chan string, receipts),
		}
		registerIngestionBatches(env, enrichment, enrichment)
		batch := content.DispatchBatch{ID: "batch", WorkQueue: workqueue.Live}
		for i := range receipts {
			batch.Receipts = append(batch.Receipts, content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)})
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			env.ExecuteWorkflow(ingestionBatchWorkflow, batch)
		}()
		// Let every runnable receipt advance while enrichment is held. If
		// enrichment owns Stage-1 slots, the remaining receipts cannot run.
		synctest.Wait()
		seen := make(map[string]bool, receipts)
		for len(enrichment.ready) > 0 {
			id := <-enrichment.ready
			if seen[id] {
				t.Errorf("receipt %s ran twice", id)
			}
			seen[id] = true
		}
		if len(seen) != receipts {
			t.Errorf("only %d/%d receipts reached retrieval readiness while enrichment was held", len(seen), receipts)
		}
		select {
		case <-done:
			t.Errorf("batch finished before enrichment was released: %v", env.GetWorkflowError())
		default:
		}

		close(enrichment.release)
		<-done
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		if len(enrichment.enriched) != receipts || len(enrichment.released) != receipts || len(enrichment.violations) != 0 {
			t.Fatalf("enriched %d, released %d, violations %v", len(enrichment.enriched), len(enrichment.released), enrichment.violations)
		}
		if enrichment.peakEnrich > ingestionEnrichConcurrency {
			t.Fatalf("peak concurrent enrichment %d exceeds its bound %d", enrichment.peakEnrich, ingestionEnrichConcurrency)
		}
	})
}

type heldEnrichment struct {
	*stageSteps
	started chan struct{}
	release chan struct{}
	ready   chan string
}

func (s *heldEnrichment) Run(ctx context.Context, _, id string) error {
	// Stage 2 has a receipt in flight before the other baselines can finish.
	if id != "0" {
		select {
		case <-s.started:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.ready <- id
	return nil
}

func (s *heldEnrichment) Enrich(ctx context.Context, _, id string) error {
	s.mu.Lock()
	s.enriching++
	s.peakEnrich = max(s.peakEnrich, s.enriching)
	s.mu.Unlock()
	if id == "0" {
		close(s.started)
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	s.enriching--
	s.enriched[id] = true
	s.mu.Unlock()
	return nil
}

// A worker killed at any point of a receipt converges: the batch completes,
// every receipt is enriched before its pin is released, a released receipt
// never replays a step, and receipt 0, recorded complete before the kill,
// keeps that checkpoint instead of being processed again.
func TestIngestionBatchConvergesAfterWorkerKill(t *testing.T) {
	for _, tc := range []struct {
		name string
		kill killPoint
	}{
		{"after run before enrich", killAfterRun},
		{"after enrich before heartbeat", killAfterEnrich},
		{"during release", killDuringRelease},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := simulateStages(t, stageScenario{receipts: 4, kill: tc.kill})
			s := r.steps
			if !s.killed {
				t.Fatal("the worker was never killed")
			}
			if len(s.enriched) != 4 || len(s.released) != 4 {
				t.Fatalf("enriched %v released %v, want all four", s.enriched, s.released)
			}
			if s.runCalls["0"] != 1 || s.enrichCalls["0"] != 1 {
				t.Fatalf("receipt 0 completed before the kill but ran %d and enriched %d times", s.runCalls["0"], s.enrichCalls["0"])
			}
			if tc.kill == killAfterEnrich && s.enrichCalls["1"] != 2 {
				t.Fatalf("receipt 1 died before recording its enrichment but was enriched %d times, want a retry", s.enrichCalls["1"])
			}
		})
	}
}

// Cancelling a batch stops each lane within its current step: a step that
// still completes after the cancellation is not followed by another one.
func TestIngestionBatchCancellationStopsWithinOneStep(t *testing.T) {
	for _, queue := range []string{workqueue.Live, workqueue.Bulk} {
		t.Run(queue, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			slots := ingestionReceiptConcurrency
			if queue == workqueue.Bulk {
				slots = 8
				ctx = workqueue.WithBulkLimiter(ctx, workqueue.NewBulkLimiter(workqueue.AIMDConfig{Min: 1, Initial: slots, Max: slots, RecoveryWindow: 4}))
			}
			var suite testsuite.WorkflowTestSuite
			env := suite.NewTestWorkflowEnvironment()
			env.SetWorkerOptions(worker.Options{BackgroundActivityContext: ctx})
			in := content.DispatchBatch{ID: "batch", WorkQueue: queue}
			for i := range slots + 1 {
				in.Receipts = append(in.Receipts, content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)})
			}
			started := make(chan string, len(in.Receipts))
			release := make(chan struct{})
			steps := &cancelBatchSteps{t: t, started: started, release: release}
			registerIngestionBatches(env, steps, unpinned{})
			done := make(chan error, 1)
			go func() {
				// Exercise a single activity attempt so workflow retries cannot
				// obscure which steps started after cancellation.
				env.ExecuteWorkflow(func(ctx workflow.Context) error {
					ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
						StartToCloseTimeout: time.Minute,
						RetryPolicy:         &sdktemporal.RetryPolicy{MaximumAttempts: 1},
					})
					return workflow.ExecuteActivity(ctx, ingestionBatchActivity, in).Get(ctx, nil)
				})
				done <- env.GetWorkflowError()
			}()
			// Occupy every slot before cancellation, with one receipt still
			// waiting for admission. In-flight baseline writes can finish.
			for i := range slots {
				select {
				case <-started:
				case err := <-done:
					close(release)
					t.Fatalf("activity ended with only %d of %d steps running: %v", i, slots, err)
				}
			}
			cancel()
			close(release)
			if err := <-done; err == nil {
				t.Fatal("cancelled activity reported success")
			}
			if len(started) != 0 {
				t.Errorf("another receipt started after filling the slots: %s", <-started)
			}
		})
	}
}

type cancelBatchSteps struct {
	t       *testing.T
	started chan<- string
	release <-chan struct{}
}

func (s *cancelBatchSteps) Run(ctx context.Context, _, id string) error {
	s.started <- id
	<-s.release
	if !errors.Is(ctx.Err(), context.Canceled) {
		s.t.Errorf("receipt %s finished Run with context error %v, want cancellation", id, ctx.Err())
	}
	return nil
}

func (s *cancelBatchSteps) Normalize(_ context.Context, _, id string) error {
	s.t.Errorf("receipt %s entered normalization after cancellation", id)
	return nil
}

func (s *cancelBatchSteps) Enrich(_ context.Context, _, id string) error {
	s.t.Errorf("receipt %s entered enrichment after cancellation", id)
	return nil
}

func BenchmarkIngestionBatchStages(b *testing.B) {
	const receipts = 64
	var r stageResult
	for b.Loop() {
		r = simulateStages(b, stageScenario{receipts: receipts})
	}
	b.ReportMetric(float64(r.stage1P50)/float64(time.Millisecond), "stage1_p50_ms")
	b.ReportMetric(float64(r.stage1P95)/float64(time.Millisecond), "stage1_p95_ms")
	b.ReportMetric(receipts/r.total.Seconds(), "docs/s")
	b.ReportMetric(float64(r.peakGoroutines), "peak_goroutines")
	b.ReportMetric(float64(r.steps.peakEnrich), "peak_enrich")
	b.ReportMetric(float64(r.payload)/receipts, "payload_B/receipt")
}

type stageScenario struct {
	receipts int
	kill     killPoint
}

type stageResult struct {
	steps                *stageSteps
	stage1P50, stage1P95 time.Duration // virtual time to retrieval_ready
	total                time.Duration // virtual time to batch completion
	peakGoroutines       int
	payload              int // activity input and result bytes
}

// simulateStages runs one batch workflow through the Temporal test suite with
// step latencies on a virtual clock.
func simulateStages(tb testing.TB, sc stageScenario) stageResult {
	tb.Helper()
	var suite testsuite.WorkflowTestSuite
	suite.SetLogger(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
	env := suite.NewTestWorkflowEnvironment()
	env.SetTestTimeout(time.Minute) // a stall guard; the clock is virtual
	clock := &virtualClock{}
	s := &stageSteps{clock: clock, kill: sc.kill, ready: map[string]time.Duration{}, enriched: map[string]bool{}, released: map[string]bool{}, runCalls: map[string]int{}, enrichCalls: map[string]int{}}
	if sc.kill != noKill {
		s.slowRun, s.fastEnrich = "1", "0"
	}
	registerIngestionBatches(env, s, s)
	dc := converter.GetDefaultDataConverter()
	size := func(v any) int {
		p, err := dc.ToPayload(v)
		if err != nil {
			tb.Fatal(err)
		}
		return len(p.GetData())
	}
	payload := 0
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, args converter.EncodedValues) {
		s.mu.Lock()
		s.dead = false // a new attempt runs on a live worker
		s.mu.Unlock()
		if info.ActivityType.Name != ingestionBatchActivity {
			return
		}
		var in content.DispatchBatch
		if err := args.Get(&in); err != nil {
			tb.Error(err)
		}
		s.mu.Lock()
		payload += size(in)
		s.mu.Unlock()
	})
	env.SetOnActivityCompletedListener(func(info *activity.Info, result converter.EncodedValue, err error) {
		if info.ActivityType.Name != ingestionBatchActivity || err != nil {
			return
		}
		var out ingestionBatchResult
		if err := result.Get(&out); err != nil {
			tb.Error(err)
		}
		s.mu.Lock()
		payload += size(out)
		s.mu.Unlock()
	})
	in := content.DispatchBatch{ID: "batch", WorkQueue: workqueue.Live}
	for i := range sc.receipts {
		in.Receipts = append(in.Receipts, content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)})
	}
	done := make(chan struct{})
	go func() { defer close(done); env.ExecuteWorkflow(ingestionBatchWorkflow, in) }()
	clock.Drive(tb, done)
	if err := env.GetWorkflowError(); err != nil {
		tb.Fatal(err)
	}
	for _, g := range otherGoroutines() {
		if strings.Contains(g, "orchestration/temporal.processReceipt") || strings.Contains(g, "orchestration/temporal.registerIngestionBatches") {
			tb.Fatalf("goroutine leaked after the batch completed:\n%s", g)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.violations) > 0 {
		tb.Fatalf("orchestration violations: %v", s.violations)
	}
	r := stageResult{steps: s, total: clock.Now(), peakGoroutines: clock.peakGoroutines, payload: payload}
	ready := slices.Sorted(maps.Values(s.ready))
	if len(ready) > 0 {
		percentile := func(p int) time.Duration { return ready[(len(ready)*p+99)/100-1] }
		r.stage1P50, r.stage1P95 = percentile(50), percentile(95)
	}
	return r
}

type killPoint int

const (
	noKill            killPoint = iota
	killAfterRun                // receipt 1 is retrieval_ready; its worker dies before Enrich
	killAfterEnrich             // receipt 1 is enriched; its worker dies before recording it
	killDuringRelease           // the worker dies while releasing completed receipts
)

var errWorkerKilled = errors.New("worker killed")

// stageSteps fakes Run and Enrich latencies on the virtual clock, and the
// pinner, so it observes what the orchestration does: when each receipt
// became retrieval_ready, concurrent enrichment, and any step started after
// cancellation or release. Enrichment is idempotent, as processing.Service's.
// A killed worker fails every step until the next attempt starts.
type stageSteps struct {
	clock                 *virtualClock
	kill                  killPoint
	slowRun, fastEnrich   string // receipts whose latencies order the kill matrix
	mu                    sync.Mutex
	ready                 map[string]time.Duration
	enriched, released    map[string]bool
	runCalls, enrichCalls map[string]int
	enriching, peakEnrich int
	dead, killed          bool
	violations            []string
}

// started records a step's start and reports whether its worker is alive.
func (s *stageSteps) started(ctx context.Context, step, id string) bool {
	if ctx.Err() != nil {
		s.violations = append(s.violations, step+" "+id+" started after cancellation")
	}
	if s.released[id] {
		s.violations = append(s.violations, step+" "+id+" started after its pin was released")
	}
	return !s.dead
}

func (s *stageSteps) Run(ctx context.Context, _, id string) error {
	s.mu.Lock()
	s.runCalls[id]++
	alive := s.started(ctx, "run", id)
	s.mu.Unlock()
	if !alive {
		return errWorkerKilled
	}
	latency := stageRunLatency
	if id == s.slowRun {
		latency *= 3
	}
	// A baseline write completes even when its caller stops waiting.
	_ = s.clock.Sleep(context.WithoutCancel(ctx), latency)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return errWorkerKilled
	}
	if _, ok := s.ready[id]; !ok {
		s.ready[id] = s.clock.Now()
	}
	return nil
}

func (s *stageSteps) Normalize(context.Context, string, string) error { return nil }

func (s *stageSteps) Enrich(ctx context.Context, _, id string) error {
	s.mu.Lock()
	s.enrichCalls[id]++
	alive := s.started(ctx, "enrich", id)
	if _, ok := s.ready[id]; !ok {
		s.violations = append(s.violations, "enrich "+id+" before retrieval_ready")
	}
	if alive && s.kill == killAfterRun && id == "1" && !s.killed {
		s.killed, s.dead, alive = true, true, false
	}
	if !alive {
		s.mu.Unlock()
		return errWorkerKilled
	}
	s.enriching++
	s.peakEnrich = max(s.peakEnrich, s.enriching)
	s.mu.Unlock()
	latency := stageEnrichLatency
	if id == s.fastEnrich {
		latency = stageRunLatency
	}
	err := s.clock.Sleep(ctx, latency)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.enriching--
	if err != nil {
		return err
	}
	if s.dead {
		return errWorkerKilled
	}
	s.enriched[id] = true
	if s.kill == killAfterEnrich && id == "1" && !s.killed {
		s.killed, s.dead = true, true
		return errWorkerKilled
	}
	return nil
}

func (s *stageSteps) Pin(ctx context.Context, _, _, _ string) (context.Context, error) {
	return ctx, nil
}

func (s *stageSteps) Release(_ context.Context, _, _, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kill == killDuringRelease && !s.killed && len(s.released) > 0 {
		s.killed = true
		return errWorkerKilled
	}
	if !s.enriched[id] {
		s.violations = append(s.violations, "release "+id+" before enrichment")
	}
	s.released[id] = true
	return nil
}

// virtualClock is the fake clock of the receipt steps. It advances to the
// earliest pending wake-up only when every other goroutine is blocked, so
// step latencies are exact virtual durations and no test waits on the wall
// clock. testing/synctest offers the same within a *testing.T only; the
// benchmark needs it too.
type virtualClock struct {
	mu             sync.Mutex
	now            time.Duration
	seq            int
	events         []virtualEvent
	peakGoroutines int
}

type virtualEvent struct {
	at   time.Duration
	seq  int
	fire func()
}

func (c *virtualClock) Now() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Sleep blocks for d of virtual time, or until ctx ends.
func (c *virtualClock) Sleep(ctx context.Context, d time.Duration) error {
	woke := make(chan struct{})
	c.mu.Lock()
	c.seq++
	seq := c.seq
	c.events = append(c.events, virtualEvent{at: c.now + d, seq: seq, fire: func() { close(woke) }})
	c.mu.Unlock()
	select {
	case <-woke:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		c.events = slices.DeleteFunc(c.events, func(e virtualEvent) bool { return e.seq == seq })
		c.mu.Unlock()
		return ctx.Err()
	}
}

// Drive advances the clock until done is closed and every other goroutine is
// blocked again. It fails instead of hanging when nothing can advance.
func (c *virtualClock) Drive(tb testing.TB, done <-chan struct{}) {
	tb.Helper()
	stall := time.Now().Add(time.Minute)
	for {
		goroutines := otherGoroutines()
		if !allBlocked(goroutines) {
			runtime.Gosched()
			continue
		}
		c.mu.Lock()
		c.peakGoroutines = max(c.peakGoroutines, len(goroutines))
		select {
		case <-done:
			c.mu.Unlock()
			return
		default:
		}
		if len(c.events) == 0 {
			c.mu.Unlock()
			if time.Now().After(stall) {
				tb.Fatalf("virtual clock stalled at %v with no pending step:\n%s", c.Now(), strings.Join(goroutines, "\n\n"))
			}
			runtime.Gosched()
			continue
		}
		c.now = max(c.now, slices.MinFunc(c.events, func(a, b virtualEvent) int { return cmp.Compare(a.at, b.at) }).at)
		var due []virtualEvent
		c.events = slices.DeleteFunc(c.events, func(e virtualEvent) bool {
			if e.at <= c.now {
				due = append(due, e)
				return true
			}
			return false
		})
		c.mu.Unlock()
		slices.SortFunc(due, func(a, b virtualEvent) int { return cmp.Compare(a.seq, b.seq) })
		for _, e := range due {
			e.fire()
		}
	}
}

// otherGoroutines returns the stacks of every goroutine but the caller, from
// one stop-the-world snapshot.
func otherGoroutines() []string {
	buf := make([]byte, 256<<10)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			// The caller's own stack comes first.
			return strings.Split(string(buf[:n]), "\n\n")[1:]
		}
		buf = make([]byte, 2*len(buf))
	}
}

// allBlocked reports whether every goroutine waits on another one, so only
// the clock can make progress.
func allBlocked(goroutines []string) bool {
	for _, g := range goroutines {
		state, _, _ := strings.Cut(g[strings.IndexByte(g, '[')+1:], "]")
		state, _, _ = strings.Cut(state, ",")
		switch state {
		case "running", "runnable", "syscall", "preempted", "copystack", "GC assist wait", "GC assist marking":
			return false
		}
	}
	return true
}

// A stalled derive wave must retry without shrinking admission for the next
// wave. Fake time lets the actual receipt deadline expire in the activity.
func TestBulkIngestionDeriveBudgetExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const receipts = 8
		lim := workqueue.NewBulkLimiter(workqueue.AIMDConfig{Min: 1, Initial: receipts, Max: receipts})
		var suite testsuite.WorkflowTestSuite
		suite.SetLogger(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
		env := suite.NewTestWorkflowEnvironment()
		env.SetTestTimeout(2 * time.Minute)
		env.SetWorkerOptions(worker.Options{BackgroundActivityContext: workqueue.WithBulkLimiter(t.Context(), lim)})
		var attempts sync.Map
		var stalls, recovered atomic.Int32
		steps := &bulkLimiterSteps{run: func(ctx context.Context, _, id string) error {
			if _, retry := attempts.LoadOrStore(id, true); !retry {
				<-ctx.Done()
				stalls.Add(1)
				if id == "0" {
					return nil
				}
				return fmt.Errorf("derive stalled: %w", ctx.Err())
			}
			if got := lim.Limit(); got != receipts {
				t.Errorf("retry of receipt %s saw AIMD limit %d, want %d", id, got, receipts)
			}
			<-time.After(time.Second) // one second of healthy derive work on the fake clock
			recovered.Add(1)
			return nil
		}}
		registerIngestionBatches(env, steps, unpinned{})
		in := content.DispatchBatch{ID: "derive-stalls", WorkQueue: workqueue.Bulk}
		for i := range receipts {
			in.Receipts = append(in.Receipts, content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)})
		}
		started := time.Now()
		env.ExecuteWorkflow(ingestionBatchWorkflow, in)
		if err := env.GetWorkflowError(); err != nil {
			t.Fatal(err)
		}
		if stalls.Load() != receipts || recovered.Load() != receipts {
			t.Fatalf("stalls=%d retries completed=%d, want %d of each", stalls.Load(), recovered.Load(), receipts)
		}
		stats := lim.Stats()
		if stats.DeriveBudgetExpiries != receipts {
			t.Errorf("recorded %d local expiries, want %d", stats.DeriveBudgetExpiries, receipts)
		}
		t.Logf("stalls=%d retries completed=%d final limit=%d elapsed=%s", stalls.Load(), recovered.Load(), stats.Limit, time.Since(started))
	})
}

// Owns dynamic AIMD BulkLimiter fan-out control and strict live-over-bulk
// priority in ingestion batches: bulk batches stay bounded by the dynamic AIMD
// limit (instead of static 32-goroutine burst), halve on retryable saturation,
// ramp up on healthy completions, and immediately yield to active live batches.
func TestIngestionBatchBulkLimiterAIMDAndLivePriority(t *testing.T) {
	t.Run("bulk batch adapts dynamically via AIMD and never bursts statically", func(t *testing.T) {
		lim := workqueue.NewBulkLimiter(workqueue.AIMDConfig{
			Min:            1,
			Initial:        2,
			Max:            4,
			RecoveryWindow: 4,
			AdditiveStep:   1,
		})
		var suite testsuite.WorkflowTestSuite
		suite.SetLogger(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
		env := suite.NewTestWorkflowEnvironment()
		env.SetWorkerOptions(worker.Options{BackgroundActivityContext: workqueue.WithBulkLimiter(context.Background(), lim)})

		started := make(chan string, 16)
		// Receipt 0 is released alone so its 429 lands before any other
		// receipt completes: only admissions after the backoff feed recovery,
		// so letting the scheduler order the 503 made the outcome a race.
		releaseFirst := make(chan struct{})
		release := make(chan struct{})
		releaseAll := func() {
			select {
			case <-releaseFirst:
			default:
				close(releaseFirst)
			}
			close(release)
		}
		var active, peak atomic.Int32
		var failOnce atomic.Bool
		steps := &bulkLimiterSteps{
			run: func(ctx context.Context, _, id string) error {
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				started <- id
				if id == "0" && failOnce.CompareAndSwap(false, true) {
					<-releaseFirst
					return &plugins.PluginError{Status: http.StatusTooManyRequests, Code: "rate_limited", Retryable: true}
				}
				<-release
				return nil
			},
		}
		registerIngestionBatches(env, steps, unpinned{})

		in := content.DispatchBatch{ID: "bulk-aimd", WorkQueue: workqueue.Bulk}
		for i := 0; i < 12; i++ {
			in.Receipts = append(in.Receipts, content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)})
		}
		done := make(chan struct{})
		go func() { defer close(done); env.ExecuteWorkflow(ingestionBatchWorkflow, in) }()

		// Only Initial=2 receipts may enter concurrently (NOT static 16/32 burst).
		for i := 0; i < 2; i++ {
			select {
			case <-started:
			case <-time.After(time.Second):
				releaseAll()
				<-done
				t.Fatalf("only %d of 2 initial bulk receipts started", i)
			}
		}
		select {
		case id := <-started:
			releaseAll()
			<-done
			t.Fatalf("bulk receipt %s exceeded AIMD initial limit 2", id)
		default:
		}

		// Receipt 0 fails with a retryable 429 while receipt 1 still holds its
		// slot: the limit halves (2 -> 1) and opens a new congestion epoch.
		close(releaseFirst)
		deadline := time.Now().Add(5 * time.Second)
		for lim.Limit() != 1 {
			if time.Now().After(deadline) {
				got := lim.Limit()
				releaseAll()
				<-done
				t.Fatalf("expected 429 to halve AIMD limit 2 -> 1, got limit=%d", got)
			}
			runtime.Gosched()
		}

		// Receipt 1 was admitted before the backoff, so its success is ignored;
		// receipts 2-11 are admitted in the new epoch and their 10 healthy
		// completions ramp the limit additively: 1 + 10/RecoveryWindow(4) = 3.
		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("bulk workflow did not finish")
		}
		if err := env.GetWorkflowError(); err != nil {
			t.Fatalf("workflow error: %v", err)
		}
		if got := peak.Load(); got > 4 {
			t.Fatalf("peak bulk concurrency = %d, exceeded Max=4", got)
		}
		if got := lim.Stats().Backoffs[workqueue.ProviderThrottled]; got != 1 {
			t.Fatalf("provider throttling epochs=%d, want 1", got)
		}
		if got := lim.Limit(); got != 3 {
			t.Fatalf("expected AIMD to recover 1 -> 3 after 10 healthy post-backoff completions, got limit=%d", got)
		}
		if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
			t.Fatalf("leaked BulkLimiter accounting: %+v", st)
		}
	})

	t.Run("bulk batch yields while live batch is active and resumes on live drain", func(t *testing.T) {
		lim := workqueue.NewBulkLimiter(workqueue.AIMDConfig{Min: 1, Initial: 4, Max: 4, RecoveryWindow: 4})
		bg := workqueue.WithBulkLimiter(context.Background(), lim)

		liveEntered := make(chan struct{}, 1)
		liveRelease := make(chan struct{})
		liveSteps := &bulkLimiterSteps{
			run: func(context.Context, string, string) error {
				select {
				case liveEntered <- struct{}{}:
				default:
				}
				<-liveRelease
				return nil
			},
		}
		bulkEntered := make(chan string, 4)
		bulkSteps := &bulkLimiterSteps{
			run: func(_ context.Context, _, id string) error {
				bulkEntered <- id
				return nil
			},
		}

		var liveSuite, bulkSuite testsuite.WorkflowTestSuite
		liveSuite.SetLogger(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
		bulkSuite.SetLogger(sdklog.NewStructuredLogger(slog.New(slog.DiscardHandler)))
		liveEnv := liveSuite.NewTestWorkflowEnvironment()
		bulkEnv := bulkSuite.NewTestWorkflowEnvironment()
		liveEnv.SetWorkerOptions(worker.Options{BackgroundActivityContext: bg})
		bulkEnv.SetWorkerOptions(worker.Options{BackgroundActivityContext: bg})
		registerIngestionBatches(liveEnv, liveSteps, unpinned{})
		registerIngestionBatches(bulkEnv, bulkSteps, unpinned{})

		liveIn := content.DispatchBatch{ID: "live-batch", WorkQueue: workqueue.Live, Receipts: []content.Dispatch{{Organization: "org_a", ReceiptID: "live-0"}}}
		bulkIn := content.DispatchBatch{ID: "bulk-batch", WorkQueue: workqueue.Bulk, Receipts: []content.Dispatch{{Organization: "org_a", ReceiptID: "bulk-0"}, {Organization: "org_a", ReceiptID: "bulk-1"}}}

		liveDone := make(chan struct{})
		go func() { defer close(liveDone); liveEnv.ExecuteWorkflow(ingestionBatchWorkflow, liveIn) }()
		select {
		case <-liveEntered:
		case <-time.After(time.Second):
			close(liveRelease)
			<-liveDone
			t.Fatal("live batch never started")
		}

		// Start bulk batch while live batch is active: bulk must wait on lim.
		bulkDone := make(chan struct{})
		go func() { defer close(bulkDone); bulkEnv.ExecuteWorkflow(ingestionBatchWorkflow, bulkIn) }()
		deadline := time.Now().Add(5 * time.Second)
		for lim.Stats().BulkWaiting == 0 {
			if time.Now().After(deadline) {
				close(liveRelease)
				<-liveDone
				<-bulkDone
				t.Fatal("timed out waiting for bulk batch to queue behind active live batch")
			}
			runtime.Gosched()
		}
		select {
		case id := <-bulkEntered:
			close(liveRelease)
			<-liveDone
			<-bulkDone
			t.Fatalf("bulk receipt %s ran while live batch was active", id)
		default:
		}

		// Release live batch; bulk batch must finish cleanly.
		close(liveRelease)
		select {
		case <-liveDone:
		case <-time.After(2 * time.Second):
			t.Fatal("live batch did not finish")
		}
		select {
		case <-bulkDone:
		case <-time.After(2 * time.Second):
			t.Fatal("bulk batch did not resume after live batch finished")
		}
		if err := liveEnv.GetWorkflowError(); err != nil {
			t.Fatalf("live workflow error: %v", err)
		}
		if err := bulkEnv.GetWorkflowError(); err != nil {
			t.Fatalf("bulk workflow error: %v", err)
		}
		if len(bulkEntered) != 2 {
			t.Fatalf("bulk receipts processed = %d, want 2", len(bulkEntered))
		}
		if st := lim.Stats(); st.BulkInUse != 0 || st.BulkWaiting != 0 || st.LiveActive != 0 {
			t.Fatalf("leaked BulkLimiter accounting: %+v", st)
		}
	})
}

type bulkLimiterSteps struct {
	run func(ctx context.Context, org, id string) error
}

func (s *bulkLimiterSteps) Run(ctx context.Context, org, id string) error {
	return s.run(ctx, org, id)
}
func (*bulkLimiterSteps) Normalize(context.Context, string, string) error { return nil }
func (*bulkLimiterSteps) Enrich(context.Context, string, string) error    { return nil }

type releaseAllPins struct {
	unpinned
	calls int
	work  []WorkRef
}

func (p *releaseAllPins) ReleaseAll(_ context.Context, kind string, work []WorkRef) error {
	if kind != workIngestion {
		return fmt.Errorf("kind %q", kind)
	}
	p.calls++
	p.work = append(p.work, work...)
	return nil
}

type fanOutPins struct {
	unpinned
	active, peak, released atomic.Int32
	gate                   chan struct{}
}

func (p *fanOutPins) Release(context.Context, string, string, string) error {
	n := p.active.Add(1)
	defer p.active.Add(-1)
	for old := p.peak.Load(); n > old && !p.peak.CompareAndSwap(old, n); old = p.peak.Load() {
	}
	<-p.gate
	p.released.Add(1)
	return nil
}

// Completed receipts release in one round trip when the pinner batches, and
// in a bounded fan-out otherwise; every receipt is released either way.
func TestIngestionBatchReleaseBatchesPins(t *testing.T) {
	receipts := make([]content.Dispatch, 32)
	for i := range receipts {
		receipts[i] = content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)}
	}
	batch := &releaseAllPins{}
	if err := releaseReceipts(context.Background(), batch, receipts); err != nil {
		t.Fatal(err)
	}
	if batch.calls != 1 || len(batch.work) != 32 || batch.work[31] != (WorkRef{Organization: "org_a", ID: "31"}) {
		t.Fatalf("batched release %d calls for %d receipts", batch.calls, len(batch.work))
	}
	fan := &fanOutPins{gate: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- releaseReceipts(context.Background(), fan, receipts) }()
	for fan.active.Load() < releaseFanOut {
		runtime.Gosched()
	}
	close(fan.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if fan.peak.Load() != releaseFanOut || fan.released.Load() != 32 {
		t.Fatalf("fan-out peak %d released %d, want %d and 32", fan.peak.Load(), fan.released.Load(), releaseFanOut)
	}
}

type latencyPins struct{ unpinned }

func (latencyPins) Release(context.Context, string, string, string) error {
	time.Sleep(200 * time.Microsecond) // one PostgreSQL round trip
	return nil
}

// A full 32-receipt release: serial round trips (previous behavior) against
// the bounded fan-out fallback.
func BenchmarkIngestionBatchRelease(b *testing.B) {
	receipts := make([]content.Dispatch, 32)
	for i := range receipts {
		receipts[i] = content.Dispatch{Organization: "org_a", ReceiptID: fmt.Sprint(i)}
	}
	b.Run("serial", func(b *testing.B) {
		for b.Loop() {
			for _, r := range receipts {
				_ = latencyPins{}.Release(context.Background(), workIngestion, r.Organization, r.ReceiptID)
			}
		}
	})
	b.Run("fan-out", func(b *testing.B) {
		for b.Loop() {
			if err := releaseReceipts(context.Background(), latencyPins{}, receipts); err != nil {
				b.Fatal(err)
			}
		}
	})
}
