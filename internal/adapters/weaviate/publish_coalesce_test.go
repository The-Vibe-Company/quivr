package weaviate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
	"github.com/The-Vibe-Company/quivr/internal/corpus"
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

// richGeneration sets every field sameGeneration compares, with two
// elements in each slice and map so reordering and truncation show.
func richGeneration() content.Generation {
	boost := 3
	return content.Generation{
		ID: "gen", Collection: "Collection", ProfileVersion: "v1", SpaceID: "text",
		Fields: []corpus.Field{
			{Name: "title", SourcePointer: "/title", Type: "string", Roles: []string{"search", "facet"}, Boost: &boost,
				Analyzer: "standard", PartRole: "body", PartKeyPrefix: "p.", ValuePointer: "/value"},
			{Name: "tags", Type: "string", Roles: []string{"filter"}},
		},
		SourceNamespaceProjected: true, MetadataProjected: true, ItemKeywordsProjected: true, ModalityProjected: true, PersonsProjected: true,
		Spaces: []content.GenerationSpace{
			{ID: "text", Metric: "cosine", Role: content.SpaceServed, OwnerPluginID: "plugin",
				Index: &content.VectorIndex{Quantization: "rq8", RescoreLimit: -1, EF: 64, DynamicEFMin: 8,
					DynamicEFMax: 128, DynamicEFFactor: 4, InitialRescoreLimit: 10,
					MaxConnections: 16, EFConstruction: 96, FlatSearchCutoff: 20000, VectorCacheMaxObjects: 1 << 20,
					Crop: &content.VectorIndex{Quantization: "rq-1", MaxConnections: 16, InitialRescoreLimit: 64}}},
			{ID: "image", Metric: "dot"},
		},
		SpacesProjected:  true,
		IngestionRouting: &content.IngestionRouting{Default: "a", Routes: map[string]string{"text/plain": "a", "image/png": "b"}},
	}
}

// deepCopy returns v with every slice, map and pointer freshly allocated,
// equal to v but sharing no memory with it.
func deepCopy(v reflect.Value) reflect.Value {
	out := reflect.New(v.Type()).Elem()
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			p := reflect.New(v.Type().Elem())
			p.Elem().Set(deepCopy(v.Elem()))
			out.Set(p)
		}
	case reflect.Slice:
		if !v.IsNil() {
			out.Set(reflect.MakeSlice(v.Type(), v.Len(), v.Len()))
			for i := range v.Len() {
				out.Index(i).Set(deepCopy(v.Index(i)))
			}
		}
	case reflect.Map:
		if !v.IsNil() {
			out.Set(reflect.MakeMapWithSize(v.Type(), v.Len()))
			for it := v.MapRange(); it.Next(); {
				out.SetMapIndex(deepCopy(it.Key()), deepCopy(it.Value()))
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			out.Field(i).Set(deepCopy(v.Field(i)))
		}
	default:
		out.Set(v)
	}
	return out
}

// mutate changes v in place in every way reflect.DeepEqual can tell apart,
// and some it cannot (a pointer to an equal copy), calling check after each
// change and restoring v afterwards. A kind it does not know fails the
// test: sameGeneration must learn to compare it first.
func mutate(t *testing.T, path string, v reflect.Value, check func(path string)) {
	t.Helper()
	try := func(what string, to reflect.Value) {
		old := reflect.New(v.Type()).Elem()
		old.Set(v)
		v.Set(to)
		check(path + " " + what)
		v.Set(old)
	}
	switch v.Kind() {
	case reflect.String:
		try("changed", reflect.ValueOf(v.String()+"x").Convert(v.Type()))
		try("emptied", reflect.Zero(v.Type()))
	case reflect.Bool:
		try("toggled", reflect.ValueOf(!v.Bool()))
	case reflect.Int:
		try("incremented", reflect.ValueOf(int(v.Int())+1))
	case reflect.Pointer:
		if v.IsNil() {
			try("set to zero", reflect.New(v.Type().Elem()))
			return
		}
		try("cleared", reflect.Zero(v.Type()))
		try("copied", deepCopy(v))
		mutate(t, path+".*", v.Elem(), check)
	case reflect.Slice:
		if v.IsNil() {
			try("made empty", reflect.MakeSlice(v.Type(), 0, 0))
			try("given one zero element", reflect.MakeSlice(v.Type(), 1, 1))
			return
		}
		try("cleared", reflect.Zero(v.Type()))
		try("copied", deepCopy(v))
		try("grown", reflect.Append(v, reflect.Zero(v.Type().Elem())))
		if v.Len() > 0 {
			try("truncated", v.Slice(0, v.Len()-1))
		}
		if v.Len() > 1 {
			swapped := deepCopy(v)
			reflect.Swapper(swapped.Interface())(0, v.Len()-1)
			try("reordered", swapped)
		}
		for i := range v.Len() {
			mutate(t, fmt.Sprintf("%s[%d]", path, i), v.Index(i), check)
		}
	case reflect.Map:
		if v.IsNil() {
			try("made empty", reflect.MakeMap(v.Type()))
			return
		}
		try("cleared", reflect.Zero(v.Type()))
		try("copied", deepCopy(v))
		added := deepCopy(v)
		added.SetMapIndex(reflect.ValueOf("added/key"), reflect.Zero(v.Type().Elem()))
		try("given a key", added)
		for _, k := range v.MapKeys() {
			removed := deepCopy(v)
			removed.SetMapIndex(k, reflect.Value{})
			try(fmt.Sprintf("without %q", k), removed)
			value := reflect.New(v.Type().Elem()).Elem()
			value.Set(v.MapIndex(k))
			mutate(t, fmt.Sprintf("%s[%q]", path, k), value, func(p string) {
				changed := deepCopy(v)
				changed.SetMapIndex(k, value)
				try(p, changed)
			})
		}
	case reflect.Struct:
		for i := range v.NumField() {
			mutate(t, path+"."+v.Type().Field(i).Name, v.Field(i), check)
		}
	default:
		t.Fatalf("%s: kind %s is not compared by sameGeneration; extend it and this test", path, v.Kind())
	}
}

// sameGeneration decides window compatibility exactly as reflect.DeepEqual
// did, for every field of content.Generation and of the types it holds,
// including ones added later, without allocating.
func TestPublishCoalesceSameGenerationMatchesDeepEqual(t *testing.T) {
	empty := content.Generation{
		Fields: []corpus.Field{}, Spaces: []content.GenerationSpace{},
		IngestionRouting: &content.IngestionRouting{Routes: map[string]string{}},
	}
	for name, base := range map[string]content.Generation{
		"zero": {}, "empty but set": empty, "rich": richGeneration(),
	} {
		t.Run(name, func(t *testing.T) {
			want := reflect.ValueOf(&base).Elem()
			got := deepCopy(want)
			g := got.Addr().Interface().(*content.Generation)
			checks := 0
			mutate(t, "Generation", got, func(path string) {
				checks++
				for _, order := range [][2]*content.Generation{{&base, g}, {g, &base}} {
					a, b := order[0], order[1]
					if same, deep := sameGeneration(a, b), reflect.DeepEqual(*a, *b); same != deep {
						t.Errorf("%s: sameGeneration=%v, reflect.DeepEqual=%v", path, same, deep)
					}
				}
			})
			if !sameGeneration(&base, &base) || !sameGeneration(&base, g) {
				t.Fatal("a generation differs from itself or from its deep copy")
			}
			if checks == 0 {
				t.Fatal("no mutation was checked")
			}
			if allocs := testing.AllocsPerRun(100, func() { sameGeneration(&base, g) }); allocs != 0 {
				t.Fatalf("sameGeneration allocated %v times per call, want 0", allocs)
			}
		})
	}
}

// BenchmarkPublishCoalesceCompatible is the compatibility check submit runs
// under the coalescer mutex, through the publish coalescer's own compatible
// function, with the reflect.DeepEqual it replaced as the baseline. The
// window's request is compared with a caller's carrying an equal generation
// in distinct memory, the same generation (shared memory), and one differing
// only in its last compared field.
func BenchmarkPublishCoalesceCompatible(b *testing.B) {
	g := richGeneration()
	doc := ingestDocuments(b, batchGeneration(true), 1)[0]
	request := func(g content.Generation) publishRequest {
		return publishRequest{g: g, org: batchOrg, corpusID: "corpus", doc: doc}
	}
	differs := deepCopy(reflect.ValueOf(g)).Interface().(content.Generation)
	differs.IngestionRouting.Routes["image/png"] = "c"
	first := request(g)
	for _, impl := range []struct {
		name       string
		compatible func(a, b publishRequest) bool
	}{
		{"deepequal", func(a, b publishRequest) bool { return reflect.DeepEqual(a.g, b.g) }},
		{"structural", newPublishCoalescer(nil, publishCoalesceDocs, publishCoalesceWait).compatible},
	} {
		for _, tc := range []struct {
			name  string
			other publishRequest
			want  bool
		}{
			{"equal-copy", request(deepCopy(reflect.ValueOf(g)).Interface().(content.Generation)), true},
			{"shared", request(g), true},
			{"differs-last", request(differs), false},
		} {
			b.Run(impl.name+"/"+tc.name, func(b *testing.B) {
				var mu sync.Mutex
				b.ReportAllocs()
				for b.Loop() {
					mu.Lock()
					ok := impl.compatible(first, tc.other)
					mu.Unlock()
					if ok != tc.want {
						b.Fatalf("compatible=%v, want %v", ok, tc.want)
					}
				}
			})
		}
	}
}
