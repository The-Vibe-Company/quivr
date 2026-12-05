package weaviate

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// seededEmbeddings publishes docs without their embeddings through the live
// path, forgets the requests it took and returns each document's embeddings,
// as enrichment finds them after bulk ingestion.
func seededEmbeddings(tb testing.TB, f *fakeWeaviate, s *Store, g content.Generation, docs []retrieval.DocumentProjection) [][]content.EmbeddingData {
	tb.Helper()
	data := make([][]content.EmbeddingData, len(docs))
	for i, d := range docs {
		data[i] = d.Embeddings
		if err := s.Publish(context.Background(), g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
			tb.Fatal(err)
		}
	}
	f.reset()
	return data
}

// publishEmbeddingsConcurrently publishes each document's embeddings from its
// own goroutine, as concurrent enrichment workers do, and returns each
// document's result.
func publishEmbeddingsConcurrently(s *Store, g content.Generation, ctxs []context.Context, data [][]content.EmbeddingData) []error {
	errs := make([]error, len(data))
	var wg sync.WaitGroup
	for i, d := range data {
		wg.Go(func() {
			errs[i] = s.PublishEmbeddings(ctxs[i], g, batchOrg, d)
		})
	}
	wg.Wait()
	return errs
}

func TestBulkPublishEmbeddingsCongestionFailsWindowOnce(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 64, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		data := seededEmbeddings(t, f, s, g, docs)
		writes := &congestedWrites{fakeWeaviate: f, status: codes.ResourceExhausted}
		s.grpc = writes
		bulk := workqueue.WithClass(t.Context(), workqueue.Bulk)
		for i, err := range publishEmbeddingsConcurrently(s, g, sameContext(bulk, len(data)), data) {
			if !errors.Is(err, workqueue.QueueSaturated) {
				t.Errorf("document %d error=%v, want queue saturation", i, err)
			}
		}
		if writes.sends != 1 {
			t.Fatalf("writes=%d, want one failed write", writes.sends)
		}
	})
}

// Thirty-two concurrent bulk embedding publications of one tenant share one
// PublishEmbeddingsBatch call, wait exactly one window, and leave the objects
// one-at-a-time publication leaves. A live publication never waits.
func TestBulkPublishEmbeddingsCoalescesConcurrentCallers(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 32, 2, 8, 1)
	reference := newFakeWeaviate()
	rs := reference.store()
	for _, d := range seededEmbeddings(t, reference, rs, g, docs) {
		if err := rs.PublishEmbeddings(context.Background(), g, batchOrg, d); err != nil {
			t.Fatal(err)
		}
	}
	perDocument := reference.grpcCalls() + reference.restCalls()

	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		data := seededEmbeddings(t, f, s, g, docs)
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		start := time.Now()
		for i, err := range publishEmbeddingsConcurrently(s, g, sameContext(bulk, len(data)), data) {
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
		}
		if waited := time.Since(start); waited != publishCoalesceWait {
			t.Fatalf("bulk publications waited %v, want one %v window", waited, publishCoalesceWait)
		}
		if got := f.grpcCalls() + f.restCalls(); got*8 > perDocument {
			t.Fatalf("32 bulk publications sent %d requests, per-document %d, want at most an eighth", got, perDocument)
		}
		sameSnapshots(t, f.snapshot(t), reference.snapshot(t))

		live := newFakeWeaviate()
		ls := live.store()
		liveData := seededEmbeddings(t, live, ls, g, docs[:1])
		start = time.Now()
		if err := ls.PublishEmbeddings(context.Background(), g, batchOrg, liveData[0]); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("live publication waited %v, want 0", waited)
		}
	})
}

// A full window flushes without waiting for its timer.
func TestBulkPublishEmbeddingsFlushesFullWindow(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 32, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		s.embeddings = newEmbeddingCoalescer(s, 16, time.Hour)
		data := seededEmbeddings(t, f, s, g, docs)
		var groups []int
		var mu sync.Mutex
		group := s.embeddings.group
		s.embeddings.group = func(ctx context.Context, reqs []embeddingRequest, errs []error) {
			mu.Lock()
			groups = append(groups, len(reqs))
			mu.Unlock()
			group(ctx, reqs, errs)
		}
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		start := time.Now()
		for i, err := range publishEmbeddingsConcurrently(s, g, sameContext(bulk, len(data)), data) {
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("full windows waited %v, want 0", waited)
		}
		if !reflect.DeepEqual(groups, []int{16, 16}) {
			t.Fatalf("groups=%v, want two full windows of 16", groups)
		}
	})
}

// Live calls, calls without embeddings and calls after Close never enter a
// window.
func TestPublishEmbeddingsBypassesWindow(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 3, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		s.embeddings = newEmbeddingCoalescer(s, publishCoalesceDocs, time.Hour)
		data := seededEmbeddings(t, f, s, g, docs)
		s.embeddings.group = func(context.Context, []embeddingRequest, []error) {
			t.Error("a bypassing call entered a window")
		}
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		start := time.Now()
		if err := s.PublishEmbeddings(context.Background(), g, batchOrg, data[0]); err != nil {
			t.Fatal(err)
		}
		if err := s.PublishEmbeddings(bulk, g, batchOrg, nil); err != nil {
			t.Fatal(err)
		}
		s.Close()
		if err := s.PublishEmbeddings(bulk, g, batchOrg, data[1]); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("bypassing calls waited %v, want 0", waited)
		}
		if kinds := f.kinds(); kinds["segment+vectors"] != 4 {
			t.Fatalf("stored kinds=%v, want two documents enriched", kinds)
		}
	})
}

// Calls for other generations, or another description of one generation,
// never share a PublishEmbeddingsBatch call; every call still succeeds.
func TestBulkPublishEmbeddingsKeepsGenerationsApart(t *testing.T) {
	a := batchGeneration(true)
	b := a
	b.ID = "generation-b"
	// The same generation ID described with another profile: a stale or
	// concurrent view the window must not merge with a's.
	c := a
	c.ProfileVersion = "other-profile"
	docs := batchDocuments(t, a, 12, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		s.embeddings = newEmbeddingCoalescer(s, publishCoalesceDocs, time.Hour)
		gens := []content.Generation{a, b, c}
		data := make([][]content.EmbeddingData, len(docs))
		for i, d := range docs {
			g := gens[i%3]
			if err := s.Publish(context.Background(), g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
				t.Fatal(err)
			}
			data[i] = d.Embeddings
		}
		var mu sync.Mutex
		var mixed []string
		groups := 0
		group := s.embeddings.group
		s.embeddings.group = func(ctx context.Context, reqs []embeddingRequest, errs []error) {
			mu.Lock()
			groups++
			for _, r := range reqs[1:] {
				if !reflect.DeepEqual(r.g, reqs[0].g) {
					mixed = append(mixed, r.g.ID+"/"+r.g.ProfileVersion)
				}
			}
			mu.Unlock()
			group(ctx, reqs, errs)
		}
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		errs := make([]error, len(data))
		var wg sync.WaitGroup
		for i, d := range data {
			wg.Go(func() { errs[i] = s.PublishEmbeddings(bulk, gens[i%3], batchOrg, d) })
		}
		synctest.Wait()
		s.Close()
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
		}
		if len(mixed) > 0 || groups != 2 {
			t.Fatalf("groups=%d mixed=%v, want one window per generation and the other description alone", groups, mixed)
		}
		if kinds := f.kinds(); kinds["segment+vectors"] != 24 {
			t.Fatalf("stored kinds=%v, want every document enriched", kinds)
		}
	})
}

// poisonedSegment rejects every batch writing an object of one segment.
type poisonedSegment struct {
	*fakeWeaviate
	segment string
}

func (p *poisonedSegment) BatchObjects(ctx context.Context, req *pb.BatchObjectsRequest, opts ...grpc.CallOption) (*pb.BatchObjectsReply, error) {
	for _, object := range req.GetObjects() {
		if storedProperties(object)["segmentId"].GetTextValue() == p.segment {
			return nil, status.Error(codes.InvalidArgument, "rejected")
		}
	}
	return p.fakeWeaviate.BatchObjects(ctx, req, opts...)
}

// PublishEmbeddingsBatch fails every document of a rejected chunk; a window
// attributes the rejection to the document that causes it, and every sibling
// is written and succeeds.
func TestBulkPublishEmbeddingsIsolatesFailingDocument(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 8, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		data := seededEmbeddings(t, f, s, g, docs)
		s.grpc = &poisonedSegment{fakeWeaviate: f, segment: data[5][1].Artifact.SegmentID}
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		for i, err := range publishEmbeddingsConcurrently(s, g, sameContext(bulk, len(data)), data) {
			if (err != nil) != (i == 5) {
				t.Fatalf("document %d error=%v, want an error only for document 5", i, err)
			}
		}
		if kinds := f.kinds(); kinds["segment+vectors"] != 14 {
			t.Fatalf("stored kinds=%v, want the 7 healthy documents' 14 segments enriched", kinds)
		}
	})
}

// A document PublishEmbeddingsBatch itself rejects (here, one whose objects
// were never published) fails alone without retrying its siblings.
func TestBulkPublishEmbeddingsKeepsBatchAttribution(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 8, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		data := seededEmbeddings(t, f, s, g, docs[1:])
		data = append([][]content.EmbeddingData{docs[0].Embeddings}, data...)
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		for i, err := range publishEmbeddingsConcurrently(s, g, sameContext(bulk, len(data)), data) {
			if (i == 0) != errors.Is(err, retrieval.ErrProjectionMissing) || (i != 0 && err != nil) {
				t.Fatalf("document %d error=%v, want ErrProjectionMissing only for document 0", i, err)
			}
		}
		if kinds := f.kinds(); kinds["segment+vectors"] != 14 {
			t.Fatalf("stored kinds=%v, want the 7 published documents enriched", kinds)
		}
	})
}

// An unreachable Weaviate fails every document of a window from one call,
// without bisecting against it.
func TestBulkPublishEmbeddingsUnavailableFailsWindowOnce(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 8, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		data := seededEmbeddings(t, f, s, g, docs)
		f.beforeSearch = func(int) error { return status.Error(codes.Unavailable, "down") }
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		for i, err := range publishEmbeddingsConcurrently(s, g, sameContext(bulk, len(data)), data) {
			if !errors.Is(err, retrieval.ErrUnavailable) {
				t.Fatalf("document %d error=%v, want retrieval.ErrUnavailable", i, err)
			}
		}
		if f.searches != 1 || f.batches != 0 {
			t.Fatalf("searches=%d batches=%d, want one failed read and no write", f.searches, f.batches)
		}
	})
}

// A caller that leaves its window returns its context error; its embeddings
// are not published and its siblings' are.
func TestBulkPublishEmbeddingsCancelledCallerLeavesSiblings(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 4, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		data := seededEmbeddings(t, f, s, g, docs)
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		leaving, cancel := context.WithCancel(bulk)
		ctxs := sameContext(bulk, len(data))
		ctxs[0] = leaving
		var errs []error
		done := make(chan struct{})
		go func() { errs = publishEmbeddingsConcurrently(s, g, ctxs, data); close(done) }()
		synctest.Wait()
		cancel()
		<-done
		if !errors.Is(errs[0], context.Canceled) {
			t.Fatalf("cancelled caller error=%v, want context.Canceled", errs[0])
		}
		for i, err := range errs[1:] {
			if err != nil {
				t.Fatalf("sibling %d: %v", i+1, err)
			}
		}
		if kinds := f.kinds(); kinds["segment+vectors"] != 6 {
			t.Fatalf("stored kinds=%v, want the 3 remaining documents' segments enriched", kinds)
		}
	})
}

// Close publishes waiting embeddings at once and leaves no goroutine behind
// (synctest fails on any goroutine left in the bubble); later bulk
// publications do not wait.
func TestStoreCloseFlushesBulkEmbeddingWindow(t *testing.T) {
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 5, 2, 8, 1)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		s.embeddings = newEmbeddingCoalescer(s, publishCoalesceDocs, time.Hour)
		data := seededEmbeddings(t, f, s, g, docs)
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		start := time.Now()
		var errs []error
		done := make(chan struct{})
		go func() { errs = publishEmbeddingsConcurrently(s, g, sameContext(bulk, 4), data[:4]); close(done) }()
		synctest.Wait()
		s.Close()
		<-done
		for i, err := range errs {
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
		}
		if err := s.PublishEmbeddings(bulk, g, batchOrg, data[4]); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("closed store waited %v, want 0", waited)
		}
		if kinds := f.kinds(); kinds["segment+vectors"] != 10 {
			t.Fatalf("stored kinds=%v, want every document enriched", kinds)
		}
	})
}

// BenchmarkConcurrentPublishEmbeddings models 64 enrichment workers each
// publishing the embeddings of one two-segment document against a Weaviate
// serving 8 calls at once at 1 ms plus 10 µs per object: one document at a
// time (live) or through the bulk window. ns/op is one wave of 64 documents.
func BenchmarkConcurrentPublishEmbeddings(b *testing.B) {
	const workers = 64
	g := batchGeneration(true)
	docs := batchDocuments(b, g, workers, 2, 8, 1)
	for _, class := range []string{workqueue.Live, workqueue.Bulk} {
		b.Run(class, func(b *testing.B) {
			ctx := workqueue.WithClass(context.Background(), class)
			calls := 0
			for b.Loop() {
				b.StopTimer()
				// A fresh seeded store per wave measures first enrichment,
				// not replay.
				f := newFakeWeaviate()
				s := f.store()
				data := seededEmbeddings(b, f, s, g, docs)
				s.grpc = &slowWeaviate{fakeWeaviate: f, slots: make(chan struct{}, 8), rtt: time.Millisecond, perObject: 10 * time.Microsecond}
				b.StartTimer()
				for i, err := range publishEmbeddingsConcurrently(s, g, sameContext(ctx, workers), data) {
					if err != nil {
						b.Fatalf("document %d: %v", i, err)
					}
				}
				s.Close()
				calls += f.grpcCalls() + f.restCalls()
			}
			b.ReportMetric(float64(calls)/float64(b.N*workers), "rpcs/doc")
		})
	}
}
