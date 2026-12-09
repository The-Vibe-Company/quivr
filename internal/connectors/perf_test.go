package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
	"golang.org/x/sync/errgroup"
)

// trackingPollingStore counts BeginPoll calls, active/peak pinned connections,
// and releases, with optional hooks for simulating latency, archiving, or errors.
type trackingPollingStore struct {
	*fakeRuns
	active      atomic.Int32
	peak        atomic.Int32
	begins      atomic.Int64
	releases    atomic.Int64
	overlapSeen atomic.Bool
	archived    atomic.Bool
	err         atomic.Pointer[error]
	onBegin     func(ctx context.Context) error
	onRelease   func()
	rtt         time.Duration
}

func (s *trackingPollingStore) BeginPoll(ctx context.Context, _, _ string, _ int64) (func(), bool, error) {
	s.begins.Add(1)
	if s.rtt > 0 {
		// Model BEGIN + SELECT ... FOR SHARE (2 PG RTTs).
		timer := time.NewTimer(2 * s.rtt)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, false, ctx.Err()
		}
	}
	if s.onBegin != nil {
		if err := s.onBegin(ctx); err != nil {
			return nil, false, err
		}
	}
	if ep := s.err.Load(); ep != nil && *ep != nil {
		return nil, false, *ep
	}
	if s.archived.Load() {
		return nil, false, nil
	}
	cur := s.active.Add(1)
	if cur > 1 {
		s.overlapSeen.Store(true)
	}
	for prev := s.peak.Load(); cur > prev; prev = s.peak.Load() {
		if s.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if s.rtt > 0 {
				// Model ROLLBACK (1 PG RTT).
				time.Sleep(s.rtt)
			}
			s.releases.Add(1)
			s.active.Add(-1)
			if s.onRelease != nil {
				s.onRelease()
			}
		})
	}
	return release, true, nil
}

func TestPollGateSharesSingleConnectionAcross32Workers(t *testing.T) {
	store := &trackingPollingStore{}
	gate := newPollGate(store, "org_a", "connector_1", 1, time.Now)
	defer gate.close()

	const workers = MaxSubmissionConcurrency // 32
	ready := make(chan struct{}, workers)
	proceed := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			release, active, err := gate.acquire(context.Background())
			if err != nil || !active {
				t.Errorf("acquire: active=%v err=%v", active, err)
				return
			}
			ready <- struct{}{}
			<-proceed
			release()
			// Double release must be a safe no-op.
			release()
		}()
	}
	for range workers {
		<-ready
	}
	if peak := store.peak.Load(); peak != 1 {
		t.Fatalf("peak concurrent BeginPoll connections = %d, want 1", peak)
	}
	if begins := store.begins.Load(); begins != 1 {
		t.Fatalf("BeginPoll calls = %d, want 1", begins)
	}
	close(proceed)
	wg.Wait()
	if active := store.active.Load(); active != 0 {
		t.Fatalf("active connections after release = %d, want 0", active)
	}
	if releases := store.releases.Load(); releases != 1 {
		t.Fatalf("underlying releases = %d, want 1", releases)
	}
}

func TestPollGateFairnessDrainsAndRotates(t *testing.T) {
	t.Run("max admits drains with zero lock overlap", func(t *testing.T) {
		var archiveOnRelease atomic.Bool
		store := &trackingPollingStore{}
		store.onRelease = func() {
			if archiveOnRelease.Load() {
				// Runs during the zero-lock gap before any new BeginPoll may start.
				store.archived.Store(true)
			}
		}
		gate := newPollGate(store, "org_a", "connector_1", 1, time.Now)
		gate.maxAdmits = 4
		defer gate.close()

		// Fill lease #1 to its admit limit of 4.
		releases := make([]func(), 4)
		for i := range releases {
			rel, active, err := gate.acquire(context.Background())
			if err != nil || !active {
				t.Fatalf("acquire %d: active=%v err=%v", i, active, err)
			}
			releases[i] = rel
		}
		if store.begins.Load() != 1 {
			t.Fatalf("begins=%d, want 1", store.begins.Load())
		}

		// 5th caller must block until lease #1 drains and releases.
		fifthResult := make(chan bool, 1)
		go func() {
			rel, active, err := gate.acquire(context.Background())
			if err != nil {
				t.Errorf("5th acquire err: %v", err)
			}
			if rel != nil {
				rel()
			}
			fifthResult <- active
		}()

		// Release 3 of 4 holders; 5th must still be waiting.
		for i := range 3 {
			releases[i]()
		}
		select {
		case active := <-fifthResult:
			t.Fatalf("5th caller admitted before lease drained (active=%v)", active)
		case <-time.After(15 * time.Millisecond):
		}

		// Flip archive during the upcoming release gap, then release the 4th holder.
		archiveOnRelease.Store(true)
		releases[3]()

		select {
		case active := <-fifthResult:
			if active {
				t.Fatal("5th caller did not observe archive after lease drain")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("5th caller did not wake after lease drained")
		}
		if store.overlapSeen.Load() || store.peak.Load() != 1 {
			t.Fatalf("leases overlapped during rotation: peak=%d overlap=%v", store.peak.Load(), store.overlapSeen.Load())
		}
		if store.begins.Load() != 2 || store.releases.Load() != 1 || store.active.Load() != 0 {
			t.Fatalf("begins=%d releases=%d active=%d", store.begins.Load(), store.releases.Load(), store.active.Load())
		}
	})

	t.Run("max age drains and rotates", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		store := &trackingPollingStore{}
		gate := newPollGate(store, "org_a", "connector_1", 1, clock)
		gate.maxAge = 100 * time.Millisecond
		gate.maxAdmits = 1000
		defer gate.close()

		rel1, active, err := gate.acquire(context.Background())
		if err != nil || !active {
			t.Fatalf("acquire 1: active=%v err=%v", active, err)
		}

		// Advance clock past maxAge; next caller must wait for rel1 to drain.
		mu.Lock()
		now = now.Add(150 * time.Millisecond)
		mu.Unlock()

		got2 := make(chan func(), 1)
		go func() {
			rel, active, err := gate.acquire(context.Background())
			if err != nil || !active {
				t.Errorf("acquire 2: active=%v err=%v", active, err)
				return
			}
			got2 <- rel
		}()

		select {
		case <-got2:
			t.Fatal("caller 2 bypassed maxAge drain")
		case <-time.After(15 * time.Millisecond):
		}

		rel1()
		select {
		case rel2 := <-got2:
			rel2()
		case <-time.After(2 * time.Second):
			t.Fatal("caller 2 did not acquire after drain")
		}
		if store.begins.Load() != 2 || store.releases.Load() != 2 || store.peak.Load() != 1 {
			t.Fatalf("begins=%d releases=%d peak=%d", store.begins.Load(), store.releases.Load(), store.peak.Load())
		}
	})
}

func TestPollGateOpenerCancellationAndCleanShutdown(t *testing.T) {
	t.Run("opener cancel lets live waiter succeed", func(t *testing.T) {
		firstStarted := make(chan struct{})
		store := &trackingPollingStore{}
		var calls atomic.Int32
		store.onBegin = func(ctx context.Context) error {
			if calls.Add(1) == 1 {
				close(firstStarted)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		gate := newPollGate(store, "org_a", "connector_1", 1, time.Now)
		defer gate.close()

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1 := make(chan error, 1)
		go func() {
			_, _, err := gate.acquire(ctx1)
			err1 <- err
		}()
		<-firstStarted

		got2 := make(chan error, 1)
		go func() {
			rel, active, err := gate.acquire(context.Background())
			if err == nil && !active {
				err = errors.New("expected active lease")
			}
			if rel != nil {
				rel()
			}
			got2 <- err
		}()
		// Give waiter a moment to attach to the in-flight open, then cancel opener.
		time.Sleep(10 * time.Millisecond)
		cancel1()

		if err := <-err1; !errors.Is(err, context.Canceled) {
			t.Fatalf("opener err = %v, want context.Canceled", err)
		}
		if err := <-got2; err != nil {
			t.Fatalf("live waiter err = %v, want nil", err)
		}
		if store.active.Load() != 0 {
			t.Fatalf("leaked active lease: %d", store.active.Load())
		}
	})

	t.Run("close waits for in-flight open and releases cleanly", func(t *testing.T) {
		inBegin := make(chan struct{})
		allowReturn := make(chan struct{})
		store := &trackingPollingStore{}
		store.onBegin = func(context.Context) error {
			close(inBegin)
			<-allowReturn
			return nil
		}
		gate := newPollGate(store, "org_a", "connector_1", 1, time.Now)

		acquireDone := make(chan bool, 1)
		go func() {
			_, active, _ := gate.acquire(context.Background())
			acquireDone <- active
		}()
		<-inBegin

		closeDone := make(chan struct{})
		go func() {
			gate.close()
			close(closeDone)
		}()
		time.Sleep(10 * time.Millisecond)
		select {
		case <-closeDone:
			t.Fatal("close returned while BeginPoll was still in flight")
		default:
		}
		close(allowReturn)

		<-closeDone
		if active := <-acquireDone; active {
			t.Fatal("acquire returned active after close")
		}
		if store.active.Load() != 0 || store.releases.Load() != 1 {
			t.Fatalf("shutdown leaked connection: active=%d releases=%d", store.active.Load(), store.releases.Load())
		}
		// Idempotent close.
		gate.close()
	})
}

// concurrentGrants is a race-safe BlobGrants fake for high-concurrency tests.
type concurrentGrants struct {
	mu       sync.Mutex
	sessions map[string]uploads.Session
	stored   map[string]string
	blobs    map[string]string
}

func newConcurrentGrants() *concurrentGrants {
	return &concurrentGrants{
		sessions: map[string]uploads.Session{},
		stored:   map[string]string{},
		blobs:    map[string]string{},
	}
}

func (g *concurrentGrants) put(url, b string) {
	g.mu.Lock()
	g.stored[url] = b
	g.mu.Unlock()
}

func (g *concurrentGrants) Grant(_ context.Context, org string, req uploads.Request) (uploads.Session, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := content.StableID("blob", org, req.SHA256, req.MediaType)
	if _, ok := g.blobs[id]; ok {
		return uploads.Session{State: "verified", BlobID: id}, nil
	}
	s := uploads.Session{
		ID:        "upload-" + req.Key,
		State:     "awaiting_upload",
		UploadURL: "https://storage.invalid/" + req.Key,
		SHA256:    req.SHA256,
		MediaType: req.MediaType,
	}
	g.sessions[s.ID] = s
	return s, nil
}

func (g *concurrentGrants) ConfirmGrant(_ context.Context, org, id string) (uploads.Session, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[id]
	b, ok := g.stored[s.UploadURL]
	if !ok {
		s.State, s.ErrorCode = "awaiting_upload", "verification_unavailable"
		return s, nil
	}
	s.State, s.BlobID = "verified", content.StableID("blob", org, s.SHA256, s.MediaType)
	g.blobs[s.BlobID] = b
	return s, nil
}

type concurrentBatchIngest struct {
	mu         sync.Mutex
	accepted   []content.Command
	batchCalls atomic.Int64
	single     atomic.Int64
	pollStore  *trackingPollingStore
	pollHeldAt atomic.Bool
}

func (f *concurrentBatchIngest) TrustedAccept(_ context.Context, _, _ string, c content.Command) (content.Receipt, error) {
	f.single.Add(1)
	f.mu.Lock()
	f.accepted = append(f.accepted, c)
	f.mu.Unlock()
	return content.Receipt{ID: "r-" + c.Key, NewRevision: true}, nil
}

func (f *concurrentBatchIngest) TrustedWithdraw(context.Context, string, string, content.Withdrawal) (content.Receipt, error) {
	return content.Receipt{ID: "w"}, nil
}

func (f *concurrentBatchIngest) TrustedAcceptBatch(_ context.Context, _, _ string, commands []content.Command, _ int) []content.AcceptanceResult {
	f.batchCalls.Add(1)
	if f.pollStore != nil && f.pollStore.active.Load() != 0 {
		f.pollHeldAt.Store(true)
	}
	f.mu.Lock()
	f.accepted = append(f.accepted, commands...)
	f.mu.Unlock()
	out := make([]content.AcceptanceResult, len(commands))
	for i, c := range commands {
		out[i] = content.AcceptanceResult{Receipt: content.Receipt{ID: "r-" + c.Key, NewRevision: true}}
	}
	return out
}

type concurrentExchanger struct {
	pages      []Page
	grants     *concurrentGrants
	payloads   map[string]string
	onDescribe func(ctx context.Context, req AttachmentRequest) (AttachmentDescription, error)
	onUpload   func(ctx context.Context, req AttachmentRequest, g UploadGrant) error
	describes  atomic.Int64
	uploads    atomic.Int64
}

func (c *concurrentExchanger) Descriptor() Descriptor {
	return Descriptor{
		Kind:               "fixture",
		ConfigSchema:       []byte(`{"type":"object"}`),
		DefaultInterval:    time.Minute,
		MaxAttachmentBytes: 1 << 20,
		Attachments:        c,
	}
}

func (c *concurrentExchanger) Fetch(_ context.Context, req FetchRequest) (Page, error) {
	if req.PageInRun >= len(c.pages) {
		return Page{Checkpoint: json.RawMessage(`{"done":true}`)}, nil
	}
	return c.pages[req.PageInRun], nil
}

func (c *concurrentExchanger) DescribeAttachment(ctx context.Context, req AttachmentRequest) (AttachmentDescription, error) {
	c.describes.Add(1)
	if c.onDescribe != nil {
		return c.onDescribe(ctx, req)
	}
	b := c.payloads[req.Attachment.Ref]
	return AttachmentDescription{SizeBytes: int64(len(b)), SHA256: content.Hash([]byte(b))}, nil
}

func (c *concurrentExchanger) UploadAttachment(ctx context.Context, req AttachmentRequest, g UploadGrant) error {
	c.uploads.Add(1)
	if c.onUpload != nil {
		return c.onUpload(ctx, req, g)
	}
	c.grants.put(g.URL, c.payloads[req.Attachment.Ref])
	return nil
}

func makeAttachmentPage(n, concurrency int) ([]Item, map[string]string) {
	items := make([]Item, n)
	payloads := make(map[string]string, n)
	for i := range n {
		ref := fmt.Sprintf("ref-%d", i)
		body := fmt.Sprintf("payload-content-%d", i)
		payloads[ref] = body
		items[i] = Item{
			RecordKey: fmt.Sprintf("rec-%d", i),
			Revision:  fmt.Sprintf("rev-%d", i),
			Manifest:  &content.Manifest{Kind: "manifest", Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "hello"}}}},
			Attachments: []Attachment{
				{Key: "att-1", Role: "attachment", MediaType: "text/plain", Ref: ref},
			},
		}
	}
	return items, payloads
}

func TestAcquirerConcurrentAttachmentPagePinsOnePollConnection(t *testing.T) {
	for _, queue := range []string{workqueue.Live, workqueue.Bulk} {
		t.Run(queue, func(t *testing.T) {
			const n = 32
			items, payloads := makeAttachmentPage(n, MaxSubmissionConcurrency)
			grants := newConcurrentGrants()

			// Synchronize the first wave of workers so they hold pollGate simultaneously.
			waveSize := n
			if queue == workqueue.Bulk {
				waveSize = content.MaxTrustedAcceptBatch // 25
			}
			var inWave atomic.Int32
			waveReady := make(chan struct{})
			ex := &concurrentExchanger{
				pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: MaxSubmissionConcurrency}},
				grants:   grants,
				payloads: payloads,
				onUpload: func(ctx context.Context, req AttachmentRequest, g UploadGrant) error {
					if inWave.Add(1) == int32(waveSize) {
						close(waveReady)
					}
					select {
					case <-waveReady:
					case <-ctx.Done():
						return ctx.Err()
					}
					grants.put(g.URL, payloads[req.Attachment.Ref])
					return nil
				},
			}
			registry, err := NewRegistry(ex)
			if err != nil {
				t.Fatal(err)
			}
			sealer, _ := NewSealer(testDeploymentKey)
			runs := &fakeRuns{target: Target{
				Instance: Instance{
					WorkQueue:    queue,
					Organization: "org_a",
					ID:           "connector_1",
					CorpusID:     "corpus_1",
					Namespace:    "wire",
					Kind:         "fixture",
					Config:       json.RawMessage(`{}`),
					Enabled:      true,
				},
				RunSequence: 7,
			}}
			pollStore := &trackingPollingStore{fakeRuns: runs}
			ingest := &concurrentBatchIngest{pollStore: pollStore}
			waiting := int64(0)
			a := Acquirer{
				Store:    pollStore,
				Queues:   &importBacklog{waiting: waiting},
				Registry: registry,
				Sealer:   sealer,
				Ingest:   ingest,
				Blobs:    grants,
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := a.Run(ctx, "org_a", "connector_1", 7); err != nil {
				t.Fatal(err)
			}
			if len(ingest.accepted) != n || len(runs.checkpoints) != 1 || runs.finished[0] != nil {
				t.Fatalf("accepted=%d checkpoints=%d finished=%+v", len(ingest.accepted), len(runs.checkpoints), runs.finished)
			}
			if pollStore.peak.Load() != 1 {
				t.Fatalf("peak pinned poll connections = %d, want 1", pollStore.peak.Load())
			}
			if pollStore.active.Load() != 0 {
				t.Fatalf("leaked active poll connections = %d", pollStore.active.Load())
			}
			if ingest.pollHeldAt.Load() {
				t.Fatal("poll lock was still held when TrustedAcceptBatch ran")
			}
		})
	}
}

type countingSingleReceipts struct {
	keys  map[string]bool
	calls atomic.Int64
	rtt   time.Duration
}

func (r *countingSingleReceipts) HasReceipt(ctx context.Context, _, key string) (bool, error) {
	r.calls.Add(1)
	if r.rtt > 0 {
		timer := time.NewTimer(r.rtt)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		}
	}
	return r.keys[key], nil
}

type countingBatchReceipts struct {
	countingSingleReceipts
	batchCalls atomic.Int64
	batchKeys  atomic.Int64
	returnNil  bool
	err        error
}

func (r *countingBatchReceipts) HasReceipts(ctx context.Context, _ string, keys []string) (map[string]bool, error) {
	r.batchCalls.Add(1)
	r.batchKeys.Add(int64(len(keys)))
	if r.rtt > 0 {
		timer := time.NewTimer(r.rtt)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
	if r.err != nil {
		return nil, r.err
	}
	if r.returnNil {
		return nil, nil
	}
	out := make(map[string]bool, len(keys))
	for _, k := range keys {
		if r.keys[k] {
			out[k] = true
		}
	}
	return out, nil
}

func TestAcquirerBatchesReceiptChecksWhenSupported(t *testing.T) {
	for _, tc := range []struct {
		name        string
		queue       string
		concurrency int
		returnNil   bool
		knownCount  int
	}{
		{name: "serial", queue: workqueue.Live, concurrency: 0, knownCount: 40},
		{name: "concurrent live", queue: workqueue.Live, concurrency: 16, knownCount: 40},
		{name: "batched bulk", queue: workqueue.Bulk, concurrency: 32, knownCount: 40},
		{name: "nil map response skips per-item fallback", queue: workqueue.Bulk, concurrency: 16, returnNil: true, knownCount: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const total = 100
			items, payloads := makeAttachmentPage(total, tc.concurrency)
			known := map[string]bool{}
			for i := range tc.knownCount {
				k := itemReceiptKey("connector_1", items[i].RecordKey, items[i].Revision)
				known[k] = true
			}
			grants := newConcurrentGrants()
			ex := &concurrentExchanger{
				pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: tc.concurrency}},
				grants:   grants,
				payloads: payloads,
			}
			registry, err := NewRegistry(ex)
			if err != nil {
				t.Fatal(err)
			}
			sealer, _ := NewSealer(testDeploymentKey)
			runs := &fakeRuns{target: Target{
				Instance: Instance{
					WorkQueue:    tc.queue,
					Organization: "org_a",
					ID:           "connector_1",
					CorpusID:     "corpus_1",
					Namespace:    "wire",
					Kind:         "fixture",
					Config:       json.RawMessage(`{}`),
					Enabled:      true,
				},
				RunSequence: 3,
			}}
			ingest := &concurrentBatchIngest{}
			receipts := &countingBatchReceipts{
				countingSingleReceipts: countingSingleReceipts{keys: known},
				returnNil:              tc.returnNil,
			}
			a := Acquirer{
				Store:    runs,
				Queues:   &importBacklog{waiting: 0},
				Registry: registry,
				Sealer:   sealer,
				Ingest:   ingest,
				Blobs:    grants,
				Receipts: receipts,
			}
			if err := a.Run(context.Background(), "org_a", "connector_1", 3); err != nil {
				t.Fatal(err)
			}
			wantAccepted := total - tc.knownCount
			if len(ingest.accepted) != wantAccepted {
				t.Fatalf("accepted=%d, want %d", len(ingest.accepted), wantAccepted)
			}
			if ex.describes.Load() != int64(wantAccepted) || ex.uploads.Load() != int64(wantAccepted) {
				t.Fatalf("describes=%d uploads=%d, want %d (known items must skip transfer)", ex.describes.Load(), ex.uploads.Load(), wantAccepted)
			}
			if receipts.batchCalls.Load() != 1 || receipts.calls.Load() != 0 || receipts.batchKeys.Load() != total {
				t.Fatalf("batchCalls=%d singleCalls=%d batchKeys=%d, want 1 / 0 / %d", receipts.batchCalls.Load(), receipts.calls.Load(), receipts.batchKeys.Load(), total)
			}
		})
	}
}

func TestAcquirerBatchReceiptErrorsAndFallback(t *testing.T) {
	t.Run("batch error fails run without advancing checkpoint", func(t *testing.T) {
		items, payloads := makeAttachmentPage(10, 4)
		grants := newConcurrentGrants()
		ex := &concurrentExchanger{
			pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: 4}},
			grants:   grants,
			payloads: payloads,
		}
		registry, err := NewRegistry(ex)
		if err != nil {
			t.Fatal(err)
		}
		sealer, _ := NewSealer(testDeploymentKey)
		runs := &fakeRuns{target: Target{
			Instance:    Instance{Organization: "org_a", ID: "connector_1", CorpusID: "corpus_1", Namespace: "wire", Kind: "fixture", Config: json.RawMessage(`{}`), Enabled: true},
			RunSequence: 3,
		}}
		ingest := &concurrentBatchIngest{}
		receipts := &countingBatchReceipts{err: errors.New("db unavailable")}
		a := Acquirer{Store: runs, Registry: registry, Sealer: sealer, Ingest: ingest, Blobs: grants, Receipts: receipts}
		if err := a.Run(context.Background(), "org_a", "connector_1", 3); err != nil {
			t.Fatal(err)
		}
		if len(runs.checkpoints) != 0 || len(ingest.accepted) != 0 || ex.describes.Load() != 0 {
			t.Fatalf("checkpoints=%d accepted=%d describes=%d", len(runs.checkpoints), len(ingest.accepted), ex.describes.Load())
		}
		if len(runs.finished) != 1 || runs.finished[0] == nil || runs.finished[0].Class != ClassTransient || runs.finished[0].Code != "ingestion_unavailable" {
			t.Fatalf("finished=%+v", runs.finished)
		}
	})

	t.Run("single-only checker falls back to per-item HasReceipt", func(t *testing.T) {
		items, payloads := makeAttachmentPage(10, 4)
		known := map[string]bool{itemReceiptKey("connector_1", items[0].RecordKey, items[0].Revision): true}
		grants := newConcurrentGrants()
		ex := &concurrentExchanger{
			pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: 4}},
			grants:   grants,
			payloads: payloads,
		}
		registry, err := NewRegistry(ex)
		if err != nil {
			t.Fatal(err)
		}
		sealer, _ := NewSealer(testDeploymentKey)
		runs := &fakeRuns{target: Target{
			Instance:    Instance{Organization: "org_a", ID: "connector_1", CorpusID: "corpus_1", Namespace: "wire", Kind: "fixture", Config: json.RawMessage(`{}`), Enabled: true},
			RunSequence: 3,
		}}
		ingest := &concurrentBatchIngest{}
		receipts := &countingSingleReceipts{keys: known}
		a := Acquirer{Store: runs, Registry: registry, Sealer: sealer, Ingest: ingest, Blobs: grants, Receipts: receipts}
		if err := a.Run(context.Background(), "org_a", "connector_1", 3); err != nil {
			t.Fatal(err)
		}
		if receipts.calls.Load() != 10 || len(ingest.accepted) != 9 {
			t.Fatalf("single calls=%d accepted=%d, want 10 / 9", receipts.calls.Load(), len(ingest.accepted))
		}
	})

	t.Run("duplicate unknown key on same page falls back safely", func(t *testing.T) {
		items, payloads := makeAttachmentPage(2, 2)
		items[1] = items[0] // duplicate (RecordKey, Revision) on same page
		grants := newConcurrentGrants()
		ex := &concurrentExchanger{
			pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: 2, AllowRepeatedRecordKeys: true}},
			grants:   grants,
			payloads: payloads,
		}
		registry, err := NewRegistry(ex)
		if err != nil {
			t.Fatal(err)
		}
		sealer, _ := NewSealer(testDeploymentKey)
		runs := &fakeRuns{target: Target{
			Instance:    Instance{Organization: "org_a", ID: "connector_1", CorpusID: "corpus_1", Namespace: "wire", Kind: "fixture", Config: json.RawMessage(`{}`), Enabled: true},
			RunSequence: 3,
		}}
		ingest := &concurrentBatchIngest{}
		receipts := &countingBatchReceipts{countingSingleReceipts: countingSingleReceipts{keys: map[string]bool{}}}
		a := Acquirer{Store: runs, Registry: registry, Sealer: sealer, Ingest: ingest, Blobs: grants, Receipts: receipts}
		if err := a.Run(context.Background(), "org_a", "connector_1", 3); err != nil {
			t.Fatal(err)
		}
		if receipts.batchCalls.Load() != 1 || receipts.batchKeys.Load() != 1 || receipts.calls.Load() != 2 {
			t.Fatalf("batchCalls=%d batchKeys=%d singleCalls=%d, want 1 / 1 / 2", receipts.batchCalls.Load(), receipts.batchKeys.Load(), receipts.calls.Load())
		}
	})
}

func TestPageStopImmediatelyCancelsSiblingFetches(t *testing.T) {
	for _, queue := range []string{workqueue.Bulk, workqueue.Live} {
		for _, tc := range []struct {
			name      string
			stopErr   error
			wantClass ErrorClass
			wantCode  string
			archived  bool
		}{
			{name: "access error", stopErr: AccessError("mailbox_access_denied"), wantClass: ClassAccess, wantCode: "mailbox_access_denied"},
			{name: "transient error", stopErr: TransientError("rate_limited"), wantClass: ClassTransient, wantCode: "rate_limited"},
			{name: "archived corpus", stopErr: corpus.ErrArchived, archived: true},
		} {
			t.Run(queue+"/"+tc.name, func(t *testing.T) {
				const total = 25
				const concurrency = 16
				items, payloads := makeAttachmentPage(total, concurrency)
				grants := newConcurrentGrants()

				// 15 siblings block waiting ONLY on ctx.Done(). The failing item
				// (rec-10, intentionally NOT index 0 to test error precedence!) triggers
				// once enough siblings are in-flight.
				var siblingsInFlight atomic.Int32
				var siblingsCanceled atomic.Int32
				siblingsReady := make(chan struct{})
				const wantInFlight = 8

				ex := &concurrentExchanger{
					pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: concurrency}},
					grants:   grants,
					payloads: payloads,
					onDescribe: func(ctx context.Context, req AttachmentRequest) (AttachmentDescription, error) {
						if req.RecordKey == "rec-10" {
							select {
							case <-siblingsReady:
							case <-ctx.Done():
								return AttachmentDescription{}, ctx.Err()
							}
							return AttachmentDescription{}, tc.stopErr
						}
						if siblingsInFlight.Add(1) == wantInFlight {
							close(siblingsReady)
						}
						<-ctx.Done()
						siblingsCanceled.Add(1)
						return AttachmentDescription{}, ctx.Err()
					},
				}
				registry, err := NewRegistry(ex)
				if err != nil {
					t.Fatal(err)
				}
				sealer, _ := NewSealer(testDeploymentKey)
				runs := &fakeRuns{target: Target{
					Instance: Instance{
						WorkQueue:    queue,
						Organization: "org_a",
						ID:           "connector_1",
						CorpusID:     "corpus_1",
						Namespace:    "wire",
						Kind:         "fixture",
						Config:       json.RawMessage(`{}`),
						Enabled:      true,
					},
					RunSequence: 5,
				}}
				pollStore := &trackingPollingStore{fakeRuns: runs}
				ingest := &concurrentBatchIngest{pollStore: pollStore}
				a := Acquirer{
					Store:    pollStore,
					Queues:   &importBacklog{waiting: 0},
					Registry: registry,
					Sealer:   sealer,
					Ingest:   ingest,
					Blobs:    grants,
				}

				// Tight timeout proves siblings aborted immediately via errgroup.WithContext.
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := a.Run(ctx, "org_a", "connector_1", 5); err != nil {
					t.Fatal(err)
				}
				if siblingsCanceled.Load() < wantInFlight {
					t.Fatalf("canceled siblings = %d, want >= %d", siblingsCanceled.Load(), wantInFlight)
				}
				if len(runs.checkpoints) != 0 || len(ingest.accepted) != 0 || ingest.batchCalls.Load() != 0 {
					t.Fatalf("doomed page committed or accepted: checkpoints=%d accepted=%d batchCalls=%d", len(runs.checkpoints), len(ingest.accepted), ingest.batchCalls.Load())
				}
				if pollStore.active.Load() != 0 {
					t.Fatalf("leaked active poll connection after cancellation: %d", pollStore.active.Load())
				}
				if tc.archived {
					if len(runs.finished) != 0 {
						t.Fatalf("archived run must return without FinishRun: %+v", runs.finished)
					}
					return
				}
				if len(runs.finished) != 1 || runs.finished[0] == nil || runs.finished[0].Class != tc.wantClass || runs.finished[0].Code != tc.wantCode {
					t.Fatalf("root error shadowed or lost: finished=%+v, want %s/%s", runs.finished, tc.wantClass, tc.wantCode)
				}
			})
		}
	}
}

func TestParentContextCancellationNeverCommitsCheckpoint(t *testing.T) {
	for _, queue := range []string{workqueue.Bulk, workqueue.Live} {
		t.Run(queue, func(t *testing.T) {
			items, payloads := makeAttachmentPage(25, 8)
			grants := newConcurrentGrants()
			ctx, cancel := context.WithCancel(context.Background())
			ex := &concurrentExchanger{
				pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: 8}},
				grants:   grants,
				payloads: payloads,
				onDescribe: func(ctx context.Context, _ AttachmentRequest) (AttachmentDescription, error) {
					cancel()
					return AttachmentDescription{}, ctx.Err()
				},
			}
			registry, err := NewRegistry(ex)
			if err != nil {
				t.Fatal(err)
			}
			sealer, _ := NewSealer(testDeploymentKey)
			runs := &fakeRuns{target: Target{
				Instance:    Instance{WorkQueue: queue, Organization: "org_a", ID: "connector_1", CorpusID: "corpus_1", Namespace: "wire", Kind: "fixture", Config: json.RawMessage(`{}`), Enabled: true},
				RunSequence: 5,
			}}
			ingest := &concurrentBatchIngest{}
			a := Acquirer{Store: runs, Queues: &importBacklog{waiting: 0}, Registry: registry, Sealer: sealer, Ingest: ingest, Blobs: grants}
			if err := a.Run(ctx, "org_a", "connector_1", 5); err != nil {
				t.Fatal(err)
			}
			if len(runs.checkpoints) != 0 || len(runs.finished) != 1 || runs.finished[0] == nil || runs.finished[0].Code != "ingestion_unavailable" {
				t.Fatalf("parent cancel committed or misreported: checkpoints=%d finished=%+v", len(runs.checkpoints), runs.finished)
			}
		})
	}
}

// Paired before/after benchmarks proving:
// 1. Shared refcounted pollGate: 32 -> 1 pinned PG connection, 300 -> 3 PG RTTs (-297 RTTs per 100-item wave).
// 2. Batched HasReceipts: 100 -> 1 receipt RTT (-99 RTTs per 100-item page).
// 3. Page-stop errgroup.WithContext: immediate sibling fetch cancellation on page-stop.

func BenchmarkPollGate100Items32Workers(b *testing.B) {
	const (
		items   = 100
		workers = MaxSubmissionConcurrency // 32
		pgRTT   = 500 * time.Microsecond
		ioWork  = 2 * time.Millisecond
	)

	b.Run("before_per_worker_begin_poll", func(b *testing.B) {
		var totalBegins, peakMax int64
		b.ResetTimer()
		for b.Loop() {
			store := &trackingPollingStore{rtt: pgRTT}
			var g errgroup.Group
			g.SetLimit(workers)
			for range items {
				g.Go(func() error {
					rel, active, err := store.BeginPoll(context.Background(), "org_a", "connector_1", 1)
					if err != nil || !active {
						return errors.New("inactive")
					}
					defer rel()
					time.Sleep(ioWork)
					return nil
				})
			}
			_ = g.Wait()
			totalBegins += store.begins.Load()
			if p := int64(store.peak.Load()); p > peakMax {
				peakMax = p
			}
		}
		b.StopTimer()
		beginsPerOp := float64(totalBegins) / float64(b.N)
		b.ReportMetric(float64(peakMax), "peak_pg_conns")
		b.ReportMetric(beginsPerOp, "begin_polls/op")
		b.ReportMetric(beginsPerOp*3, "pg_rtts/op")
	})

	b.Run("after_shared_refcounted_poll_gate", func(b *testing.B) {
		var totalBegins, peakMax int64
		b.ResetTimer()
		for b.Loop() {
			store := &trackingPollingStore{rtt: pgRTT}
			gate := newPollGate(store, "org_a", "connector_1", 1, time.Now)
			var g errgroup.Group
			g.SetLimit(workers)
			for range items {
				g.Go(func() error {
					rel, active, err := gate.acquire(context.Background())
					if err != nil || !active {
						return errors.New("inactive")
					}
					defer rel()
					time.Sleep(ioWork)
					return nil
				})
			}
			_ = g.Wait()
			gate.close()
			totalBegins += store.begins.Load()
			if p := int64(store.peak.Load()); p > peakMax {
				peakMax = p
			}
		}
		b.StopTimer()
		beginsPerOp := float64(totalBegins) / float64(b.N)
		b.ReportMetric(float64(peakMax), "peak_pg_conns")
		b.ReportMetric(beginsPerOp, "begin_polls/op")
		b.ReportMetric(beginsPerOp*3, "pg_rtts/op")
	})
}

func BenchmarkBatchReceiptChecks100Items(b *testing.B) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(previous)

	const (
		total = 100
		pgRTT = 500 * time.Microsecond
	)
	items, payloads := makeAttachmentPage(total, MaxSubmissionConcurrency)
	known := make(map[string]bool, total)
	for i := range total {
		known[itemReceiptKey("connector_1", items[i].RecordKey, items[i].Revision)] = true
	}

	runBench := func(b *testing.B, batched bool) {
		var totalRTTs int64
		sealer, _ := NewSealer(testDeploymentKey)
		b.ResetTimer()
		for b.Loop() {
			grants := newConcurrentGrants()
			ex := &concurrentExchanger{
				pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: MaxSubmissionConcurrency}},
				grants:   grants,
				payloads: payloads,
			}
			registry, err := NewRegistry(ex)
			if err != nil {
				b.Fatal(err)
			}
			runs := &fakeRuns{target: Target{
				Instance:    Instance{WorkQueue: workqueue.Bulk, Organization: "org_a", ID: "connector_1", CorpusID: "corpus_1", Namespace: "wire", Kind: "fixture", Config: json.RawMessage(`{}`), Enabled: true},
				RunSequence: 1,
			}}
			ingest := &concurrentBatchIngest{}
			a := Acquirer{
				Store:    runs,
				Queues:   &importBacklog{waiting: 0},
				Registry: registry,
				Sealer:   sealer,
				Ingest:   ingest,
				Blobs:    grants,
			}
			if batched {
				r := &countingBatchReceipts{countingSingleReceipts: countingSingleReceipts{keys: known, rtt: pgRTT}}
				a.Receipts = r
				if err := a.Run(context.Background(), "org_a", "connector_1", 1); err != nil {
					b.Fatal(err)
				}
				totalRTTs += r.batchCalls.Load() + r.calls.Load()
			} else {
				r := &countingSingleReceipts{keys: known, rtt: pgRTT}
				a.Receipts = r
				if err := a.Run(context.Background(), "org_a", "connector_1", 1); err != nil {
					b.Fatal(err)
				}
				totalRTTs += r.calls.Load()
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(totalRTTs)/float64(b.N), "receipt_rtts/op")
	}

	b.Run("before_per_item_has_receipt", func(b *testing.B) { runBench(b, false) })
	b.Run("after_batched_has_receipts", func(b *testing.B) { runBench(b, true) })
}

func BenchmarkPageStopSiblingCancellation(b *testing.B) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	defer slog.SetDefault(previous)

	const (
		chunkSize    = content.MaxTrustedAcceptBatch // 25
		siblingDelay = 30 * time.Millisecond
		failDelay    = 1 * time.Millisecond
	)
	items, payloads := makeAttachmentPage(chunkSize, chunkSize)
	sealer, _ := NewSealer(testDeploymentKey)

	b.Run("before_no_sibling_cancel", func(b *testing.B) {
		var completedSiblings int64
		b.ResetTimer()
		for b.Loop() {
			grants := newConcurrentGrants()
			ex := &concurrentExchanger{
				pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: chunkSize}},
				grants:   grants,
				payloads: payloads,
				onDescribe: func(ctx context.Context, req AttachmentRequest) (AttachmentDescription, error) {
					if req.RecordKey == "rec-0" {
						time.Sleep(failDelay)
						return AttachmentDescription{}, AccessError("token_revoked")
					}
					timer := time.NewTimer(siblingDelay)
					select {
					case <-timer.C:
						return AttachmentDescription{SizeBytes: 5, SHA256: content.Hash([]byte("hello"))}, nil
					case <-ctx.Done():
						timer.Stop()
						return AttachmentDescription{}, ctx.Err()
					}
				},
			}
			// Replay the old bare errgroup.Group without context cancellation.
			var group errgroup.Group
			group.SetLimit(chunkSize)
			var doneCount atomic.Int64
			for _, item := range items {
				group.Go(func() error {
					_, err := ex.DescribeAttachment(context.Background(), AttachmentRequest{RecordKey: item.RecordKey, Attachment: item.Attachments[0]})
					if err == nil {
						doneCount.Add(1)
					}
					return nil
				})
			}
			_ = group.Wait()
			completedSiblings += doneCount.Load()
		}
		b.StopTimer()
		b.ReportMetric(float64(completedSiblings)/float64(b.N), "wasted_siblings/op")
	})

	b.Run("after_errgroup_with_context", func(b *testing.B) {
		var completedSiblings, canceledSiblings int64
		b.ResetTimer()
		for b.Loop() {
			grants := newConcurrentGrants()
			var doneCount, cancelCount atomic.Int64
			ex := &concurrentExchanger{
				pages:    []Page{{Items: items, Checkpoint: json.RawMessage(`{"step":1}`), SubmissionConcurrency: chunkSize}},
				grants:   grants,
				payloads: payloads,
				onDescribe: func(ctx context.Context, req AttachmentRequest) (AttachmentDescription, error) {
					if req.RecordKey == "rec-0" {
						time.Sleep(failDelay)
						return AttachmentDescription{}, AccessError("token_revoked")
					}
					timer := time.NewTimer(siblingDelay)
					select {
					case <-timer.C:
						doneCount.Add(1)
						return AttachmentDescription{SizeBytes: 5, SHA256: content.Hash([]byte("hello"))}, nil
					case <-ctx.Done():
						timer.Stop()
						cancelCount.Add(1)
						return AttachmentDescription{}, ctx.Err()
					}
				},
			}
			registry, err := NewRegistry(ex)
			if err != nil {
				b.Fatal(err)
			}
			runs := &fakeRuns{target: Target{
				Instance:    Instance{WorkQueue: workqueue.Bulk, Organization: "org_a", ID: "connector_1", CorpusID: "corpus_1", Namespace: "wire", Kind: "fixture", Config: json.RawMessage(`{}`), Enabled: true},
				RunSequence: 1,
			}}
			a := Acquirer{
				Store:    runs,
				Queues:   &importBacklog{waiting: 0},
				Registry: registry,
				Sealer:   sealer,
				Ingest:   &concurrentBatchIngest{},
				Blobs:    grants,
			}
			if err := a.Run(context.Background(), "org_a", "connector_1", 1); err != nil {
				b.Fatal(err)
			}
			completedSiblings += doneCount.Load()
			canceledSiblings += cancelCount.Load()
		}
		b.StopTimer()
		b.ReportMetric(float64(completedSiblings)/float64(b.N), "wasted_siblings/op")
		b.ReportMetric(float64(canceledSiblings)/float64(b.N), "canceled_siblings/op")
	})
}
