package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// coalesceRig drives a documentBatcher against a provider whose round trip is
// simulated on synctest's virtual clock, so a run takes no wall-clock time and
// every number below is exact and repeatable.
type coalesceRig struct {
	batcher *documentBatcher
	o       coalesceOptions
	// gpu serializes service, like one accelerator stream behind the network.
	gpu chan struct{}
	// block, when set, holds every call until the test releases it.
	block chan struct{}

	mu     sync.Mutex
	sizes  []int
	starts []time.Time
	flying int
	peak   int
}

// The default server model reproduces the measured single-accelerator figures:
// a 2-input call takes 155 ms and a 32-input call 215 ms end to end, from a
// 140 ms network round trip plus 11 ms + 2 ms per input of serialized service.
type coalesceOptions struct {
	rtt         time.Duration // network round trip, independent of batch size
	gpuBase     time.Duration // per-call service time
	gpuPerItem  time.Duration // additional service time per input
	holdDepth   int
	holdDemand  int
	batchSize   int
	batchWaitMS int
	budgetMS    int
	concurrent  int
}

func newCoalesceRig(t *testing.T, o coalesceOptions) *coalesceRig {
	t.Helper()
	rig := &coalesceRig{o: o, gpu: make(chan struct{}, 1)}
	c := testConfig("openai", "http://embeddings.invalid")
	c.BatchSize, c.BatchTokens, c.BatchWaitMS = o.batchSize, 65536, o.batchWaitMS
	c.MaxConcurrentRequests = o.concurrent
	if o.budgetMS > 0 {
		c.CallBudgetMS = o.budgetMS
	}
	p := provider{
		config: c,
		key:    "key",
		log:    slog.New(slog.DiscardHandler),
		gate:   newProviderGate(c.MaxConcurrentRequests),
		client: &http.Client{Transport: roundTripFunc(rig.roundTrip)},
	}
	rig.batcher = newDocumentBatcher(p)
	rig.batcher.holdDepth, rig.batcher.holdDemand = o.holdDepth, o.holdDemand
	return rig
}

func (r *coalesceRig) roundTrip(req *http.Request) (*http.Response, error) {
	var body struct {
		Input []string `json:"input"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.sizes = append(r.sizes, len(body.Input))
	r.starts = append(r.starts, time.Now())
	r.flying++
	r.peak = max(r.peak, r.flying)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.flying--
		r.mu.Unlock()
	}()
	if err := r.serve(req.Context(), len(body.Input)); err != nil {
		return nil, err
	}
	data := make([]map[string]any, len(body.Input))
	for n := range body.Input {
		data[n] = map[string]any{"index": n, "embedding": []float32{1, 0, 0, 0, 0, 0, 0, 0}}
	}
	encoded, _ := json.Marshal(map[string]any{"data": data})
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(encoded)), Request: req}, nil
}

func (r *coalesceRig) serve(ctx context.Context, n int) error {
	if r.block != nil {
		select {
		case <-r.block:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	pause := func(d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := pause(r.o.rtt / 2); err != nil {
		return err
	}
	select {
	case r.gpu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := pause(r.o.gpuBase + time.Duration(n)*r.o.gpuPerItem)
	<-r.gpu
	if err != nil {
		return err
	}
	return pause(r.o.rtt / 2)
}

// embed submits one document of the given passage count, as ingestion does.
func (r *coalesceRig) embed(ctx context.Context, org string, passages int) ([][]float32, error) {
	inputs := make([]string, passages)
	for n := range inputs {
		inputs[n] = fmt.Sprintf("passage %d", n)
	}
	return r.batcher.embed(ctx, org, inputs, 20*passages, "inv")
}

type coalesceStats struct {
	calls      int
	items      int
	avgBatch   float64
	fill       float64 // average batch size over BatchSize
	docsPerSec float64
	elapsed    time.Duration
	maxLatency time.Duration
	peak       int
}

func (r *coalesceRig) stats(docs int, elapsed, maxLatency time.Duration) coalesceStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := coalesceStats{calls: len(r.sizes), elapsed: elapsed, maxLatency: maxLatency, peak: r.peak}
	for _, n := range r.sizes {
		s.items += n
	}
	if s.calls > 0 {
		s.avgBatch = float64(s.items) / float64(s.calls)
		s.fill = s.avgBatch / float64(r.o.batchSize)
	}
	s.docsPerSec = float64(docs) / elapsed.Seconds()
	return s
}

// closedLoop models a rebuild: workers each embed docsEach documents, spending a
// seeded random 0-80 ms between them (tokenizing, storing) so their arrivals
// drift apart instead of staying in lockstep.
func closedLoop(t *testing.T, o coalesceOptions, workers, docsEach, passages int) coalesceStats {
	var stats coalesceStats
	synctest.Test(t, func(t *testing.T) {
		rig := newCoalesceRig(t, o)
		start := time.Now()
		var wg sync.WaitGroup
		var mu sync.Mutex
		var worst time.Duration
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := rand.New(rand.NewPCG(7, uint64(w)))
				think := func(doc int) {
					elapsed := time.Since(start)
					// Give each arrival its own offset within a virtual millisecond.
					// Batch windows and provider delays are whole milliseconds, so
					// an arrival cannot race another document's window closing.
					offset := time.Duration(doc*workers+w+1) * time.Nanosecond
					delay := time.Duration(rng.IntN(80))*time.Millisecond + offset - elapsed%time.Millisecond
					if delay <= 0 {
						delay += time.Millisecond
					}
					time.Sleep(delay)
				}
				think(0)
				for doc := range docsEach {
					began := time.Now()
					if _, err := rig.embed(t.Context(), "org", passages); err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					worst = max(worst, time.Since(began))
					mu.Unlock()
					think(doc + 1)
				}
			}()
		}
		wg.Wait()
		stats = rig.stats(workers*docsEach, time.Since(start), worst)
	})
	return stats
}

// arrivals models live traffic: one document every gap, regardless of progress.
func arrivals(t *testing.T, o coalesceOptions, docs int, gap time.Duration, passages int) (coalesceStats, []time.Duration) {
	var stats coalesceStats
	var latencies []time.Duration
	synctest.Test(t, func(t *testing.T) {
		rig := newCoalesceRig(t, o)
		start := time.Now()
		var wg sync.WaitGroup
		var mu sync.Mutex
		for range docs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				began := time.Now()
				if _, err := rig.embed(t.Context(), "org", passages); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				latencies = append(latencies, time.Since(began))
				mu.Unlock()
			}()
			time.Sleep(gap)
		}
		wg.Wait()
		stats = rig.stats(docs, time.Since(start)-gap, slices.Max(latencies))
	})
	return stats, latencies
}

func (s coalesceStats) String() string {
	return fmt.Sprintf("calls=%3d avg_batch=%5.1f fill=%3.0f%% peak_in_flight=%2d docs/s=%6.1f max_doc_latency=%v", s.calls, s.avgBatch, s.fill*100, s.peak, s.docsPerSec, s.maxLatency)
}

func (r *coalesceRig) callSizes() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sizes)
}

// submit starts one document in the background and returns its completion.
func (r *coalesceRig) submit(ctx context.Context, org string, passages int) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := r.embed(ctx, org, passages)
		done <- err
	}()
	return done
}

// serverModels are the two regimes that decide whether holding pays: a server
// whose per-call cost is small next to the network (network-bound), and one
// whose per-call cost makes many small calls queue (server-bound). The first
// reproduces measured 155 ms / 215 ms calls for 2 / 32 inputs.
var serverModels = []struct {
	name    string
	gpuBase time.Duration
}{
	{"network-bound", 11 * time.Millisecond},
	{"server-bound", 80 * time.Millisecond},
}

// Owns the choice of coalescing policy. Rebuild-style workers embed two-passage
// documents over a 140 ms network round trip to a serialized accelerator, with
// BatchSize 32, a 25 ms window and 16 concurrent requests. Three policies run
// on identical seeded workloads on a virtual clock:
//
//   - legacy: send every closed window at once (previous behaviour);
//   - hold on any call in flight (the obvious fix);
//   - default: hold only while a call is in flight and more than two full
//     batches of inputs are outstanding.
//
// Holding on any call in flight fills batches but serializes callers whenever
// concurrency fits in about one batch, so it is rejected; the default must never
// lose throughput to legacy and must fill batches once concurrency allows.
func TestDocumentBatchCoalescePolicies(t *testing.T) {
	policies := []struct {
		name          string
		depth, demand int
	}{
		{"legacy", 0, 0},
		{"hold-any", 1, 0},
		{"default", defaultCoalesceDepth, defaultCoalesceDemand},
	}
	for _, model := range serverModels {
		for _, workers := range []int{16, 32, 64, 128} {
			results := map[string]coalesceStats{}
			for _, policy := range policies {
				results[policy.name] = closedLoop(t, coalesceOptions{
					rtt: 140 * time.Millisecond, gpuBase: model.gpuBase, gpuPerItem: 2 * time.Millisecond,
					holdDepth: policy.depth, holdDemand: policy.demand, batchSize: 32, batchWaitMS: 25, concurrent: 16,
				}, workers, 12, 2)
				t.Logf("%-13s workers=%3d %-8s %v", model.name, workers, policy.name, results[policy.name])
			}
			legacy, hold, def := results["legacy"], results["hold-any"], results["default"]
			if workers <= 32 {
				// Up to two batches of outstanding passages, the default
				// should flush on the same windows as legacy.
				if def.calls != legacy.calls || def.elapsed != legacy.elapsed {
					t.Errorf("%s workers=%d: default made %d calls in %v, want legacy's %d calls in %v",
						model.name, workers, def.calls, def.elapsed, legacy.calls, legacy.elapsed)
				}
			} else {
				if def.fill < 0.9 {
					t.Errorf("%s workers=%d: default fill = %.0f%%, want >= 90%%", model.name, workers, def.fill*100)
				}
				if def.calls*2 > legacy.calls {
					t.Errorf("%s workers=%d: calls %d -> %d, want at least 2x fewer", model.name, workers, legacy.calls, def.calls)
				}
				if def.docsPerSec < 1.1*legacy.docsPerSec {
					t.Errorf("%s workers=%d: docs/s %.1f -> %.1f, want at least +10%%", model.name, workers, legacy.docsPerSec, def.docsPerSec)
				}
			}
			if model.name == "network-bound" && workers == 16 && hold.docsPerSec > 0.8*legacy.docsPerSec {
				t.Errorf("hold-any no longer loses throughput at 16 workers (%.1f vs %.1f docs/s); revisit the demand rule", hold.docsPerSec, legacy.docsPerSec)
			}
		}
	}
}

// Protects the sparse-traffic contract: a lone document waits only BatchWaitMS,
// and BatchWaitMS == 0 sends at once, whatever the policy.
func TestDocumentBatchSparseTrafficPaysOnlyTheWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		waitMS int
		want   time.Duration
	}{
		{"default window", 25, 25*time.Millisecond + 150*time.Millisecond},
		{"batching disabled", 0, 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, latencies := arrivals(t, coalesceOptions{
				rtt: 150 * time.Millisecond, holdDepth: defaultCoalesceDepth, holdDemand: defaultCoalesceDemand,
				batchSize: 32, batchWaitMS: tc.waitMS, concurrent: 16,
			}, 5, time.Second, 2)
			for _, got := range latencies {
				if got != tc.want {
					t.Fatalf("lone document latency = %v, want exactly %v", got, tc.want)
				}
			}
		})
	}
}

// One full call in flight and 40 queued passages used to miss the hold
// threshold. Late arrivals should fill the second bulk request.
func TestDocumentBatchFillsSecond64ItemRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newCoalesceRig(t, coalesceOptions{
			holdDepth: defaultCoalesceDepth, holdDemand: defaultCoalesceDemand,
			batchSize: 64, batchWaitMS: 25, concurrent: 4,
		})
		rig.block = make(chan struct{})
		var jobs []<-chan error
		for range 52 {
			jobs = append(jobs, rig.submit(t.Context(), "org", 2))
		}
		time.Sleep(30 * time.Millisecond) // virtual time, after the initial window
		synctest.Wait()
		for range 12 {
			jobs = append(jobs, rig.submit(t.Context(), "org", 2))
		}
		synctest.Wait()
		got := rig.callSizes()
		close(rig.block)
		for _, job := range jobs {
			if err := <-job; err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(got, []int{64, 64}) {
			t.Fatalf("calls before releasing the provider = %v, want [64 64]", got)
		}
	})
}

// Protects the hold rule with an explicit barrier instead of timing: with
// BatchSize 4, two full calls in flight and one input waiting is 9 outstanding
// inputs, above two batches, so the partial batch is held until it fills, a
// call completes, or the cap elapses.
func TestDocumentBatchHoldsUntilFullCompletedOrCapped(t *testing.T) {
	setup := func(t *testing.T, o coalesceOptions) (*coalesceRig, []<-chan error) {
		o.holdDepth, o.holdDemand, o.batchSize, o.batchWaitMS, o.concurrent = defaultCoalesceDepth, defaultCoalesceDemand, 4, 25, 8
		rig := newCoalesceRig(t, o)
		rig.block = make(chan struct{})
		var jobs []<-chan error
		for range 8 { // two full batches, each dispatched the moment it fills
			jobs = append(jobs, rig.submit(t.Context(), "org", 1))
		}
		synctest.Wait()
		if got := rig.callSizes(); !slices.Equal(got, []int{4, 4}) {
			t.Fatalf("full batches sent as %v, want [4 4]", got)
		}
		jobs = append(jobs, rig.submit(t.Context(), "org", 1))
		synctest.Wait()
		return rig, jobs
	}
	finish := func(t *testing.T, rig *coalesceRig, jobs []<-chan error) {
		t.Helper()
		close(rig.block)
		for _, job := range jobs {
			if err := <-job; err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("held past the window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rig, jobs := setup(t, coalesceOptions{})
			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			if got := rig.callSizes(); len(got) != 2 {
				t.Fatalf("partial batch sent while held: calls %v", got)
			}
			finish(t, rig, jobs)
		})
	})

	t.Run("full batch is sent immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rig, jobs := setup(t, coalesceOptions{})
			time.Sleep(30 * time.Millisecond) // window closed, batch held
			started := time.Now()
			for range 3 {
				jobs = append(jobs, rig.submit(t.Context(), "org", 1))
			}
			synctest.Wait()
			if got := rig.callSizes(); !slices.Equal(got, []int{4, 4, 4}) || !rig.starts[2].Equal(started) {
				t.Fatalf("calls = %v, third at +%v; want a full third call without extra wait", got, rig.starts[2].Sub(started))
			}
			finish(t, rig, jobs)
		})
	})

	t.Run("sent when a call completes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rig, jobs := setup(t, coalesceOptions{})
			time.Sleep(30 * time.Millisecond)
			rig.block <- struct{}{} // one in-flight call completes
			synctest.Wait()
			if got := rig.callSizes(); !slices.Equal(got, []int{4, 4, 1}) {
				t.Fatalf("calls = %v, want the held input sent as soon as a call completed", got)
			}
			finish(t, rig, jobs)
		})
	})

	for _, tc := range []struct {
		name     string
		budgetMS int
		want     time.Duration
	}{
		{"capped at 150 ms", 0, 150 * time.Millisecond},
		{"capped by a quarter of the call budget", 400, 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				rig, jobs := setup(t, coalesceOptions{budgetMS: tc.budgetMS})
				time.Sleep(tc.want - time.Millisecond)
				synctest.Wait()
				if got := rig.callSizes(); len(got) != 2 {
					t.Fatalf("sent %v before the cap", got)
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if got := rig.callSizes(); !slices.Equal(got, []int{4, 4, 1}) || !rig.starts[2].Equal(began.Add(tc.want)) {
					t.Fatalf("calls = %v, third at +%v, want the cap at +%v", got, rig.starts[2].Sub(began), tc.want)
				}
				finish(t, rig, jobs)
			})
		})
	}

	t.Run("other organizations are never held", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rig, jobs := setup(t, coalesceOptions{})
			time.Sleep(30 * time.Millisecond)
			jobs = append(jobs, rig.submit(t.Context(), "other", 1))
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()
			if got := rig.callSizes(); !slices.Equal(got, []int{4, 4, 1}) {
				t.Fatalf("calls = %v, want the other organization sent after its own window", got)
			}
			finish(t, rig, jobs)
		})
	})

	t.Run("batching disabled is never held", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// Admission allows all 12 calls at once, so only coalescing could
			// make an input wait for a call to complete.
			rig := newCoalesceRig(t, coalesceOptions{holdDepth: defaultCoalesceDepth, holdDemand: defaultCoalesceDemand, batchSize: 4, batchWaitMS: 0, concurrent: 12})
			rig.block = make(chan struct{})
			var jobs []<-chan error
			// Submit one input at a time so every zero-length window closes with
			// calls in flight and, from the ninth input, more than holdDemand full
			// batches outstanding: exactly when an enabled window would be held.
			for range 12 {
				jobs = append(jobs, rig.submit(t.Context(), "org", 1))
				synctest.Wait()
			}
			if got := rig.callSizes(); !slices.Equal(got, slices.Repeat([]int{1}, 12)) {
				t.Fatalf("calls = %v with calls still in flight, want 12 single-input calls", got)
			}
			finish(t, rig, jobs)
		})
	})

	t.Run("cancelled caller leaves a held batch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rig, jobs := setup(t, coalesceOptions{})
			ctx, cancel := context.WithCancel(t.Context())
			cancelled := rig.submit(ctx, "org", 1)
			synctest.Wait()
			cancel()
			if err := <-cancelled; err == nil {
				t.Fatal("cancelled caller returned no error")
			}
			time.Sleep(30 * time.Millisecond) // window closed, batch held
			rig.block <- struct{}{}
			synctest.Wait()
			if got := rig.callSizes(); !slices.Equal(got, []int{4, 4, 1}) {
				t.Fatalf("calls = %v, want the surviving input sent without the cancelled one", got)
			}
			finish(t, rig, jobs)
		})
	})
}
