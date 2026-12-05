package weaviate

import (
	"context"
	"errors"
	"net/http"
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

// ingestDocuments are bulk ingestion's documents: Publish carries no
// embeddings, which arrive later through PublishEmbeddings.
func ingestDocuments(tb testing.TB, g content.Generation, n int) []retrieval.DocumentProjection {
	docs := batchDocuments(tb, g, n, 2, 8, 1)
	for i := range docs {
		docs[i].Embeddings = nil
	}
	return docs
}

func publishIngestDocument(ctx context.Context, s *Store, g content.Generation, d retrieval.DocumentProjection) error {
	if len(d.Embeddings) > 0 {
		return s.PublishDocuments(ctx, g, batchOrg, "corpus", []retrieval.DocumentProjection{d})
	}
	return s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation)
}

// publishConcurrently publishes every document from its own goroutine, as
// concurrent ingestion workers do, and returns each document's result.
func publishConcurrently(s *Store, g content.Generation, ctxs []context.Context, docs []retrieval.DocumentProjection) []error {
	errs := make([]error, len(docs))
	var wg sync.WaitGroup
	for i, d := range docs {
		wg.Go(func() {
			errs[i] = publishIngestDocument(ctxs[i], s, g, d)
		})
	}
	wg.Wait()
	return errs
}

func sameContext(ctx context.Context, n int) []context.Context {
	ctxs := make([]context.Context, n)
	for i := range ctxs {
		ctxs[i] = ctx
	}
	return ctxs
}

// Thirty-two concurrent bulk publications of one tenant share one lookup and
// one insert, wait exactly one window, and leave the objects one-at-a-time
// publication leaves. A live publication never waits.
func TestBulkPublishCoalescesConcurrentCallers(t *testing.T) {
	g := batchGeneration(true)
	for _, tc := range []struct {
		name string
		docs []retrieval.DocumentProjection
	}{
		{"lexical baseline", ingestDocuments(t, g, 32)},
		{"baseline with vectors", batchDocuments(t, g, 32, 2, 8, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			docs := tc.docs
			reference := newFakeWeaviate()
			if err := publishEach(t.Context(), reference.store(), g, docs); err != nil {
				t.Fatal(err)
			}

			synctest.Test(t, func(t *testing.T) {
				f := newFakeWeaviate()
				s := f.store()
				bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
				start := time.Now()
				for i, err := range publishConcurrently(s, g, sameContext(bulk, len(docs)), docs) {
					if err != nil {
						t.Fatalf("document %d: %v", i, err)
					}
				}
				if waited := time.Since(start); waited != publishCoalesceWait {
					t.Fatalf("bulk publications waited %v, want one %v window", waited, publishCoalesceWait)
				}
				if f.batches != 1 || f.searches != 1 {
					t.Fatalf("32 bulk publications sent %d batches and %d lookups, want 1 each", f.batches, f.searches)
				}
				sameSnapshots(t, f.snapshot(t), reference.snapshot(t))

				live := newFakeWeaviate()
				start = time.Now()
				d := docs[0]
				if err := publishIngestDocument(context.Background(), live.store(), g, d); err != nil {
					t.Fatal(err)
				}
				if waited := time.Since(start); waited != 0 {
					t.Fatalf("live publication waited %v, want 0", waited)
				}
			})
		})
	}
}

// A full window flushes without waiting for its timer.
func TestBulkPublishFlushesFullWindow(t *testing.T) {
	g := batchGeneration(true)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		s.publishes = newPublishCoalescer(s, 16, time.Hour)
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		start := time.Now()
		for i, err := range publishConcurrently(s, g, sameContext(bulk, 32), ingestDocuments(t, g, 32)) {
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("full windows waited %v, want 0", waited)
		}
		if f.batches != 2 {
			t.Fatalf("two full windows sent %d batches, want 2", f.batches)
		}
	})
}

// poisonedWrites rejects every batch holding an object of one Version.
type poisonedWrites struct {
	*fakeWeaviate
	version string
}

func (p *poisonedWrites) BatchObjects(ctx context.Context, req *pb.BatchObjectsRequest, opts ...grpc.CallOption) (*pb.BatchObjectsReply, error) {
	for _, object := range req.GetObjects() {
		if storedProperties(object)["versionId"].GetTextValue() == p.version {
			return nil, status.Error(codes.InvalidArgument, "rejected")
		}
	}
	return p.fakeWeaviate.BatchObjects(ctx, req, opts...)
}

// A document the store rejects fails only its own caller; every sibling of
// its window is written and succeeds.
func TestBulkPublishIsolatesFailingDocument(t *testing.T) {
	g := batchGeneration(true)
	docs := ingestDocuments(t, g, 8)
	poison := docs[5].Version.ID
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		s.grpc = &poisonedWrites{fakeWeaviate: f, version: poison}
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		errs := publishConcurrently(s, g, sameContext(bulk, len(docs)), docs)
		for i, err := range errs {
			if (err != nil) != (i == 5) {
				t.Fatalf("document %d error=%v, want an error only for document 5", i, err)
			}
		}
		if kinds := f.kinds(); kinds["item"] != 7 {
			t.Fatalf("stored kinds=%v, want the 7 healthy documents' items", kinds)
		}
	})
}

// An unreachable Weaviate fails every document of a window from one lookup,
// without bisecting against it.
func TestBulkPublishLookupFailureFailsWindowOnce(t *testing.T) {
	g := batchGeneration(true)
	docs := ingestDocuments(t, g, 8)
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"unavailable", status.Error(codes.Unavailable, "down"), retrieval.ErrUnavailable},
		{"bare deadline", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeWeaviate()
				f.beforeSearch = func(int) error { return tc.err }
				s := f.store()
				bulk := workqueue.WithClass(t.Context(), workqueue.Bulk)
				for i, err := range publishConcurrently(s, g, sameContext(bulk, len(docs)), docs) {
					if !errors.Is(err, tc.want) {
						t.Fatalf("document %d error=%v, want %v", i, err, tc.want)
					}
				}
				if f.searches != 1 || f.batches != 0 {
					t.Fatalf("searches=%d batches=%d, want one failed lookup and no write", f.searches, f.batches)
				}
			})
		})
	}
}

type congestedWrites struct {
	*fakeWeaviate
	status codes.Code
	sends  int
}

func (w *congestedWrites) BatchObjects(context.Context, *pb.BatchObjectsRequest, ...grpc.CallOption) (*pb.BatchObjectsReply, error) {
	w.sends++
	return nil, status.Error(w.status, "injected dependency failure")
}

type unavailableLookups struct {
	*fakeWeaviate
	calls int
}

func (f *unavailableLookups) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/v1/graphql" {
		f.calls++
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}
	return f.fakeWeaviate.RoundTrip(r)
}

func TestBulkPublishCongestionFailsWindowOnce(t *testing.T) {
	g := batchGeneration(true)
	docs := ingestDocuments(t, g, 64)
	for _, tc := range []struct {
		code  codes.Code
		cause workqueue.Congestion
	}{
		{codes.ResourceExhausted, workqueue.QueueSaturated},
		{codes.Unavailable, workqueue.DependencyUnavailable},
		{codes.DeadlineExceeded, workqueue.DependencyTimeout},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeWeaviate()
				s := f.store()
				writes := &congestedWrites{fakeWeaviate: f, status: tc.code}
				s.grpc = writes
				bulk := workqueue.WithClass(t.Context(), workqueue.Bulk)
				for i, err := range publishConcurrently(s, g, sameContext(bulk, len(docs)), docs) {
					if !errors.Is(err, tc.cause) {
						t.Errorf("document %d error=%v, want %v", i, err, tc.cause)
					}
				}
				if writes.sends != 1 || f.searches != 1 {
					t.Fatalf("writes=%d lookups=%d, want one of each", writes.sends, f.searches)
				}
			})
		})
	}
	t.Run("REST lookup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newFakeWeaviate()
			s := f.store()
			s.grpc = nil
			lookups := &unavailableLookups{fakeWeaviate: f}
			s.Client.Transport = lookups
			bulk := workqueue.WithClass(t.Context(), workqueue.Bulk)
			for i, err := range publishConcurrently(s, g, sameContext(bulk, len(docs)), docs) {
				if !errors.Is(err, workqueue.DependencyUnavailable) {
					t.Errorf("document %d error=%v, want a dependency outage", i, err)
				}
			}
			if lookups.calls != 1 {
				t.Fatalf("REST lookups=%d, want one failed lookup", lookups.calls)
			}
		})
	})
}

// A caller that leaves its window returns its context error; its document is
// not published and its siblings are.
func TestBulkPublishCancelledCallerLeavesSiblings(t *testing.T) {
	g := batchGeneration(true)
	docs := ingestDocuments(t, g, 4)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		leaving, cancel := context.WithCancel(bulk)
		ctxs := sameContext(bulk, len(docs))
		ctxs[0] = leaving
		var errs []error
		done := make(chan struct{})
		go func() { errs = publishConcurrently(s, g, ctxs, docs); close(done) }()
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
		if kinds := f.kinds(); kinds["item"] != 3 {
			t.Fatalf("stored kinds=%v, want the 3 remaining documents' items", kinds)
		}
	})
}

// Close publishes waiting documents at once and leaves no goroutine behind;
// later bulk publications do not wait.
func TestStoreCloseFlushesBulkWindow(t *testing.T) {
	g := batchGeneration(true)
	docs := ingestDocuments(t, g, 5)
	synctest.Test(t, func(t *testing.T) {
		f := newFakeWeaviate()
		s := f.store()
		s.publishes = newPublishCoalescer(s, publishCoalesceDocs, time.Hour)
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		start := time.Now()
		var errs []error
		done := make(chan struct{})
		go func() { errs = publishConcurrently(s, g, sameContext(bulk, 4), docs[:4]); close(done) }()
		synctest.Wait()
		s.Close()
		<-done
		for i, err := range errs {
			if err != nil {
				t.Fatalf("document %d: %v", i, err)
			}
		}
		d := docs[4]
		if err := s.Publish(bulk, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(start); waited != 0 {
			t.Fatalf("closed store waited %v, want 0", waited)
		}
		if f.batches != 2 {
			t.Fatalf("batches=%d, want the flushed window and the lone publication", f.batches)
		}
	})
}

// slowWeaviate models a Weaviate that serves a bounded number of gRPC calls at
// once, each costing a round trip plus a per-object share.
type slowWeaviate struct {
	*fakeWeaviate
	slots     chan struct{}
	rtt       time.Duration
	perObject time.Duration
}

func (s *slowWeaviate) serve(objects int) {
	s.slots <- struct{}{}
	time.Sleep(s.rtt + time.Duration(objects)*s.perObject)
	<-s.slots
}

func (s *slowWeaviate) BatchObjects(ctx context.Context, req *pb.BatchObjectsRequest, opts ...grpc.CallOption) (*pb.BatchObjectsReply, error) {
	s.serve(len(req.GetObjects()))
	return s.fakeWeaviate.BatchObjects(ctx, req, opts...)
}

func (s *slowWeaviate) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	s.serve(0)
	return s.fakeWeaviate.Search(ctx, req, opts...)
}

// BenchmarkConcurrentIngestPublish models 64 ingestion workers each
// publishing one three-object document against a Weaviate serving 8 calls at
// once at 1 ms plus 10 µs per object: one document at a time (live) or
// through the bulk window. ns/op is one wave of 64 documents.
func BenchmarkConcurrentIngestPublish(b *testing.B) {
	const workers = 64
	g := batchGeneration(true)
	for _, class := range []string{workqueue.Live, workqueue.Bulk} {
		b.Run(class, func(b *testing.B) {
			ctx := workqueue.WithClass(context.Background(), class)
			docs := ingestDocuments(b, g, workers)
			calls := 0
			for b.Loop() {
				// A fresh store per wave measures first publication, not replay.
				f := newFakeWeaviate()
				s := f.store()
				s.grpc = &slowWeaviate{fakeWeaviate: f, slots: make(chan struct{}, 8), rtt: time.Millisecond, perObject: 10 * time.Microsecond}
				publishConcurrently(s, g, sameContext(ctx, workers), docs)
				s.Close()
				calls += f.grpcCalls() + f.restCalls()
			}
			b.ReportMetric(float64(calls)/float64(b.N*workers), "rpcs/doc")
		})
	}
}
