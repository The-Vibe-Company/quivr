package weaviate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

const (
	ztAttachSpaceA = "zt-space-a"
	ztAttachSpaceB = "zt-space-b"
)

// ztAttachGRPC answers the fake's searches with the named vectors a request
// asks for, as Weaviate returns them: raw little-endian payloads. The fake
// itself never returns vectors from a search. onVectorSearch, when set,
// runs before a vector search is answered and fails it with a non-nil error.
type ztAttachGRPC struct {
	*fakeWeaviate
	onVectorSearch func(req *pb.SearchRequest) error
	vectorSearches int
	searchTenants  []string
}

func (z *ztAttachGRPC) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	names := req.GetMetadata().GetVectors()
	if len(names) > 0 {
		z.fakeWeaviate.mu.Lock()
		z.vectorSearches++
		z.searchTenants = append(z.searchTenants, req.GetTenant())
		hook := z.onVectorSearch
		z.fakeWeaviate.mu.Unlock()
		if hook != nil {
			if err := hook(req); err != nil {
				return nil, err
			}
		}
	}
	reply, err := z.fakeWeaviate.Search(ctx, req, opts...)
	if err != nil || len(names) == 0 {
		return reply, err
	}
	z.fakeWeaviate.mu.Lock()
	defer z.fakeWeaviate.mu.Unlock()
	for _, result := range reply.GetResults() {
		object := z.objects[fakeKey(req.GetTenant(), result.GetMetadata().GetId())]
		if object == nil {
			continue
		}
		for _, vector := range object.message.GetVectors() {
			if slices.Contains(names, vector.GetName()) {
				result.Metadata.Vectors = append(result.Metadata.Vectors, &pb.Vectors{
					Name: vector.GetName(), VectorBytes: bytes.Clone(vector.GetVectorBytes()), Type: pb.Vectors_VECTOR_TYPE_SINGLE_FP32,
				})
			}
		}
	}
	return reply, nil
}

func (z *ztAttachGRPC) counts() (vectorSearches int, tenants []string) {
	z.fakeWeaviate.mu.Lock()
	defer z.fakeWeaviate.mu.Unlock()
	return z.vectorSearches, slices.Clone(z.searchTenants)
}

func (z *ztAttachGRPC) resetCounts() {
	z.fakeWeaviate.reset()
	z.fakeWeaviate.mu.Lock()
	defer z.fakeWeaviate.mu.Unlock()
	z.vectorSearches, z.searchTenants = 0, nil
}

// ztAttachREST serves the class schema the store writes, so named-vector
// reconciliation reads back its own vectors, and lets a test answer object
// reads that ask for vectors with a fixed status, as a throttled or
// unavailable server does.
type ztAttachREST struct {
	next         http.RoundTripper
	schema       subtenantWireSchema
	mu           sync.Mutex
	vectorStatus int
}

func (r *ztAttachREST) RoundTrip(req *http.Request) (*http.Response, error) {
	if code, body, ok := r.schema.serve(req); ok {
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: req}, nil
	}
	r.mu.Lock()
	code := r.vectorStatus
	r.mu.Unlock()
	if code != 0 && req.Method == http.MethodGet && strings.Contains(req.URL.Query().Get("include"), "vector") {
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader("{}")), Header: make(http.Header), Request: req}, nil
	}
	return r.next.RoundTrip(req)
}

func ztAttachStore(f *fakeWeaviate) (*Store, *ztAttachGRPC, *ztAttachREST) {
	rest := &ztAttachREST{next: f}
	s := newStore("http://weaviate.invalid", rest, nil)
	z := &ztAttachGRPC{fakeWeaviate: f}
	s.grpc = z
	return s, z, rest
}

func ztAttachGeneration() content.Generation {
	return content.Generation{
		ID: "generation", Collection: "ZeroTombstoneAttach", SpaceID: ztAttachSpaceA,
		ItemKeywordsProjected: true, SpacesProjected: true,
		Spaces: []content.GenerationSpace{
			{ID: ztAttachSpaceA, Metric: "cosine", Role: content.SpaceServed},
			{ID: ztAttachSpaceB, Metric: "dot"},
		},
	}
}

func ztAttachEmbedding(tb testing.TB, org, corpusID, versionID, space, segment string, seed float32) content.EmbeddingData {
	tb.Helper()
	vector := []float32{seed, seed + 0.25, -seed, 1}
	raw, err := content.VectorBytes(vector)
	if err != nil {
		tb.Fatal(err)
	}
	return content.EmbeddingData{Vector: vector, Artifact: content.Embedding{
		Organization: org, CorpusID: corpusID, VersionID: versionID, SpaceID: space,
		SegmentID: segment, Payload: content.Blob{SHA256: content.Hash(raw)},
	}}
}

func ztAttachDocument(id string) (content.Version, content.Segmentation) {
	v := content.Version{ID: "version-" + id, RecordID: "record-" + id}
	seg := content.Segmentation{ID: "segmentation-" + id, VersionID: v.ID, Recipe: "fixed",
		Segments: []content.Segment{{ID: "segment-" + id, Text: "harbour strike at dawn " + id, Title: "Title"}}}
	return v, seg
}

// ztAttachVectors returns the stored named-vector payloads of each object of
// segment, by object identity.
func ztAttachVectors(f *fakeWeaviate, segment string) map[string]map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]map[string][]byte{}
	for _, object := range f.objects {
		if object.props["segmentId"].GetTextValue() != segment {
			continue
		}
		vectors := map[string][]byte{}
		for _, v := range object.message.GetVectors() {
			vectors[v.GetName()] = bytes.Clone(v.GetVectorBytes())
		}
		out[object.message.GetUuid()] = vectors
	}
	return out
}

func ztAttachPayload(tb testing.TB, d content.EmbeddingData) []byte {
	tb.Helper()
	raw, err := content.VectorBytes(d.Vector)
	if err != nil {
		tb.Fatal(err)
	}
	return raw
}

// Attaching space B beside a stored space A keeps both named vectors on the
// one object that survives. The new set gets its own identity: the old
// identity is never upserted with a different vector map, so no write
// re-keys it in place. Replaying the attach issues no write, no object
// delete and no per-object REST vector read.
func TestZeroTombstoneAttachSpaceBPreservesSpaceA(t *testing.T) {
	ctx := context.Background()
	g := ztAttachGeneration()
	f := newFakeWeaviate()
	s, z, _ := ztAttachStore(f)
	v, seg := ztAttachDocument("a")
	segment := seg.Segments[0].ID
	if err := s.Publish(ctx, g, batchOrg, "corpus", "namespace", v, seg); err != nil {
		t.Fatal(err)
	}
	a := ztAttachEmbedding(t, batchOrg, "corpus", v.ID, ztAttachSpaceA, segment, 1)
	b := ztAttachEmbedding(t, batchOrg, "corpus", v.ID, ztAttachSpaceB, segment, 2)
	nameA, nameB := s.VectorName(g, ztAttachSpaceA), s.VectorName(g, ztAttachSpaceB)
	if nameA == nameB {
		t.Fatal("two spaces share one named vector")
	}

	if err := s.PublishEmbeddings(ctx, g, batchOrg, []content.EmbeddingData{a}); err != nil {
		t.Fatal(err)
	}
	before := ztAttachVectors(f, segment)
	if len(before) != 1 {
		t.Fatalf("objects after attaching space A = %d, want 1", len(before))
	}
	var withA string
	for id := range before {
		withA = id
	}

	z.resetCounts()
	deletedBefore := f.deleted
	if err := s.PublishEmbeddings(ctx, g, batchOrg, []content.EmbeddingData{a, b}); err != nil {
		t.Fatal(err)
	}
	after := ztAttachVectors(f, segment)
	if len(after) != 1 {
		t.Fatalf("objects after attaching space B = %d, want 1", len(after))
	}
	for id, vectors := range after {
		if id == withA {
			t.Fatal("space B was written into the space-A identity in place")
		}
		if len(vectors) != 2 || !bytes.Equal(vectors[nameA], ztAttachPayload(t, a)) || !bytes.Equal(vectors[nameB], ztAttachPayload(t, b)) {
			t.Fatalf("named vectors after attaching B = %v, want exactly A and B", vectors)
		}
	}
	if got := f.deleted - deletedBefore; got != 1 {
		t.Fatalf("objects retired while attaching B = %d, want only the superseded space-A identity", got)
	}
	if f.restCalls() != 0 {
		t.Fatalf("REST requests while attaching B = %v, want gRPC only (no PUT/PATCH)", f.rest)
	}

	// Replay: the attach is already stored, so nothing is written or deleted.
	z.resetCounts()
	deletedBefore = f.deleted
	if err := s.PublishEmbeddings(ctx, g, batchOrg, []content.EmbeddingData{b, a}); err != nil {
		t.Fatal(err)
	}
	vectorSearches, _ := z.counts()
	if f.batches != 0 || f.deleteCalls != 0 || f.deleted != deletedBefore || f.vectorGets != 0 || vectorSearches != 1 {
		t.Fatalf("replay: batches=%d deleteCalls=%d deleted=%d vectorGets=%d vectorSearches=%d; want 0/0/0/0/1",
			f.batches, f.deleteCalls, f.deleted-deletedBefore, f.vectorGets, vectorSearches)
	}
	if got := ztAttachVectors(f, segment); len(got) != 1 {
		t.Fatalf("objects after replay = %d, want 1", len(got))
	}
}

// A Stage-2 attach replayed over many segments verifies every identity in
// one batched read per window, instead of one REST read per object that
// returns every named vector.
func TestZeroTombstoneAttachReplayBatchesVerification(t *testing.T) {
	ctx := context.Background()
	g := ztAttachGeneration()
	f := newFakeWeaviate()
	s, z, _ := ztAttachStore(f)
	var data []content.EmbeddingData
	const n = 40
	for i := range n {
		v, seg := ztAttachDocument(fmt.Sprintf("%03d", i))
		if err := s.Publish(ctx, g, batchOrg, "corpus", "namespace", v, seg); err != nil {
			t.Fatal(err)
		}
		segment := seg.Segments[0].ID
		data = append(data,
			ztAttachEmbedding(t, batchOrg, "corpus", v.ID, ztAttachSpaceA, segment, float32(i+1)),
			ztAttachEmbedding(t, batchOrg, "corpus", v.ID, ztAttachSpaceB, segment, float32(i+2)))
	}
	if err := s.PublishEmbeddings(ctx, g, batchOrg, data); err != nil {
		t.Fatal(err)
	}
	stored := f.snapshot(t)
	z.resetCounts()
	if err := s.PublishEmbeddings(ctx, g, batchOrg, data); err != nil {
		t.Fatal(err)
	}
	vectorSearches, _ := z.counts()
	if f.batches != 0 || f.deleteCalls != 0 || f.vectorGets != 0 || vectorSearches != 1 {
		t.Fatalf("replay of %d segments: batches=%d deleteCalls=%d vectorGets=%d vectorSearches=%d; want 0/0/0/1",
			n, f.batches, f.deleteCalls, f.vectorGets, vectorSearches)
	}
	sameSnapshots(t, f.snapshot(t), stored)
}

// A sharded generation attaches and verifies each Version's vectors in the
// sub-tenant versionShard routes it to, and a replay touches no other tenant.
func TestZeroTombstoneAttachRoutesShardedSubTenants(t *testing.T) {
	ctx := context.Background()
	const shardCount = 4
	g := subtenantWireGeneration(shardCount, true)
	docs := subtenantWireDocuments(t, g, 16)
	f := newFakeWeaviate()
	s, z, _ := ztAttachStore(f)
	batch := make([][]content.EmbeddingData, len(docs))
	for i, d := range docs {
		if err := s.Publish(ctx, g, subtenantWireOrg, subtenantWireCorpus, d.Namespace, d.Version, d.Segmentation); err != nil {
			t.Fatal(err)
		}
		batch[i] = d.Embeddings
	}
	for i, err := range s.PublishEmbeddingsBatch(ctx, g, subtenantWireOrg, batch) {
		if err != nil {
			t.Fatalf("document %d: %v", i, err)
		}
	}
	legacy := tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)
	want := map[string]bool{}
	f.mu.Lock()
	for _, object := range f.objects {
		version := object.props["versionId"].GetTextValue()
		tenant := shardTenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, shardCount, versionShard(version, shardCount))
		if object.message.GetTenant() != tenant || tenant == legacy {
			f.mu.Unlock()
			t.Fatalf("object of %s in tenant %q, want %q", version, object.message.GetTenant(), tenant)
		}
		if object.props[itemKind].GetTextValue() == segmentKind && len(object.message.GetVectors()) != 1 {
			f.mu.Unlock()
			t.Fatalf("segment of %s carries %d vectors after attach, want 1", version, len(object.message.GetVectors()))
		}
		want[tenant] = true
	}
	f.mu.Unlock()
	if len(want) < 2 {
		t.Fatalf("documents landed in %d sub-tenants, want several", len(want))
	}

	stored := f.snapshot(t)
	z.resetCounts()
	for i, err := range s.PublishEmbeddingsBatch(ctx, g, subtenantWireOrg, batch) {
		if err != nil {
			t.Fatalf("replay document %d: %v", i, err)
		}
	}
	vectorSearches, tenants := z.counts()
	if f.batches != 0 || f.deleteCalls != 0 || f.vectorGets != 0 || vectorSearches != len(want) {
		t.Fatalf("sharded replay: batches=%d deleteCalls=%d vectorGets=%d vectorSearches=%d; want 0/0/0/%d",
			f.batches, f.deleteCalls, f.vectorGets, vectorSearches, len(want))
	}
	for _, tenant := range tenants {
		if !want[tenant] {
			t.Fatalf("replay verification read tenant %q, outside the written sub-tenants", tenant)
		}
	}
	sameSnapshots(t, f.snapshot(t), stored)
}

// ztAttachReplayed publishes one segment with both spaces and returns the
// store, ready to replay data.
func ztAttachReplayed(t *testing.T) (*Store, *fakeWeaviate, *ztAttachGRPC, *ztAttachREST, []content.EmbeddingData) {
	t.Helper()
	ctx := context.Background()
	g := ztAttachGeneration()
	f := newFakeWeaviate()
	s, z, rest := ztAttachStore(f)
	v, seg := ztAttachDocument("err")
	segment := seg.Segments[0].ID
	if err := s.Publish(ctx, g, batchOrg, "corpus", "namespace", v, seg); err != nil {
		t.Fatal(err)
	}
	data := []content.EmbeddingData{
		ztAttachEmbedding(t, batchOrg, "corpus", v.ID, ztAttachSpaceA, segment, 3),
		ztAttachEmbedding(t, batchOrg, "corpus", v.ID, ztAttachSpaceB, segment, 4),
	}
	if err := s.PublishEmbeddings(ctx, g, batchOrg, data); err != nil {
		t.Fatal(err)
	}
	z.resetCounts()
	return s, f, z, rest, data
}

func TestZeroTombstoneAttachErrors(t *testing.T) {
	g := ztAttachGeneration()

	t.Run("missing anchor", func(t *testing.T) {
		f := newFakeWeaviate()
		s, _, _ := ztAttachStore(f)
		d := ztAttachEmbedding(t, batchOrg, "corpus", "version-none", ztAttachSpaceA, "segment-none", 1)
		err := s.PublishEmbeddings(context.Background(), g, batchOrg, []content.EmbeddingData{d})
		if !errors.Is(err, retrieval.ErrProjectionMissing) {
			t.Fatalf("attach without an anchor = %v, want ErrProjectionMissing", err)
		}
		if f.batches != 0 || f.deleteCalls != 0 {
			t.Fatalf("writes=%d deletes=%d, want none", f.batches, f.deleteCalls)
		}
	})

	t.Run("identity retired before verification (404)", func(t *testing.T) {
		s, f, z, _, data := ztAttachReplayed(t)
		z.onVectorSearch = func(*pb.SearchRequest) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			for key, object := range f.objects {
				if len(object.message.GetVectors()) > 0 {
					delete(f.objects, key)
				}
			}
			return nil
		}
		err := s.PublishEmbeddings(context.Background(), g, batchOrg, data)
		if err == nil || !strings.Contains(err.Error(), "projection verification mismatch") {
			t.Fatalf("replay of a vanished identity = %v, want verification mismatch", err)
		}
		if f.batches != 0 || f.deleteCalls != 0 || f.vectorGets != 1 {
			t.Fatalf("writes=%d deletes=%d vectorGets=%d; want 0/0/1 (authoritative REST read)", f.batches, f.deleteCalls, f.vectorGets)
		}
	})

	t.Run("changed vector", func(t *testing.T) {
		s, f, _, _, data := ztAttachReplayed(t)
		f.mu.Lock()
		for _, object := range f.objects {
			if vectors := object.message.GetVectors(); len(vectors) > 0 {
				vectors[0].GetVectorBytes()[0] ^= 1
			}
		}
		f.mu.Unlock()
		err := s.PublishEmbeddings(context.Background(), g, batchOrg, data)
		if err == nil || !strings.Contains(err.Error(), "embedding projection verification failed") {
			t.Fatalf("replay over a changed vector = %v, want verification failure", err)
		}
		if f.batches != 0 || f.deleteCalls != 0 {
			t.Fatalf("writes=%d deletes=%d, want none", f.batches, f.deleteCalls)
		}
	})

	for _, test := range []struct {
		name string
		code int
		want error
	}{
		{"throttled 429", http.StatusTooManyRequests, workqueue.ProviderThrottled},
		{"unavailable 503", http.StatusServiceUnavailable, workqueue.DependencyUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, f, z, rest, data := ztAttachReplayed(t)
			z.onVectorSearch = func(*pb.SearchRequest) error { return status.Error(codes.Unavailable, "search unavailable") }
			rest.vectorStatus = test.code
			err := s.PublishEmbeddings(context.Background(), g, batchOrg, data)
			if !errors.Is(err, test.want) {
				t.Fatalf("replay with gRPC unavailable and REST %d = %v, want %v", test.code, err, test.want)
			}
			if f.batches != 0 || f.deleteCalls != 0 {
				t.Fatalf("writes=%d deletes=%d, want none", f.batches, f.deleteCalls)
			}
		})
	}

	t.Run("gRPC unavailable falls back to REST", func(t *testing.T) {
		s, f, z, _, data := ztAttachReplayed(t)
		z.onVectorSearch = func(*pb.SearchRequest) error { return status.Error(codes.ResourceExhausted, "busy") }
		if err := s.PublishEmbeddings(context.Background(), g, batchOrg, data); err != nil {
			t.Fatal(err)
		}
		if f.batches != 0 || f.deleteCalls != 0 || f.vectorGets != 1 {
			t.Fatalf("writes=%d deletes=%d vectorGets=%d; want 0/0/1", f.batches, f.deleteCalls, f.vectorGets)
		}
	})

	t.Run("context cancelled", func(t *testing.T) {
		s, f, z, _, data := ztAttachReplayed(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		z.onVectorSearch = func(*pb.SearchRequest) error {
			cancel()
			return status.Error(codes.Canceled, "cancelled")
		}
		err := s.PublishEmbeddings(ctx, g, batchOrg, data)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled replay = %v, want context.Canceled", err)
		}
		if f.batches != 0 || f.deleteCalls != 0 || f.vectorGets != 0 {
			t.Fatalf("writes=%d deletes=%d vectorGets=%d after cancellation; want none", f.batches, f.deleteCalls, f.vectorGets)
		}
	})
}

// The batched check and the per-object REST reads agree on every outcome.
func TestZeroTombstoneAttachVerificationParity(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name  string
		alter func(f *fakeWeaviate)
	}{
		{"identical", func(*fakeWeaviate) {}},
		{"changed vector", func(f *fakeWeaviate) {
			for _, object := range f.objects {
				if vectors := object.message.GetVectors(); len(vectors) > 0 {
					vectors[len(vectors)-1].GetVectorBytes()[1] ^= 2
					return
				}
			}
		}},
		{"missing vector", func(f *fakeWeaviate) {
			for _, object := range f.objects {
				if vectors := object.message.GetVectors(); len(vectors) > 1 {
					object.message.Vectors = vectors[:1]
					return
				}
			}
		}},
		{"missing object", func(f *fakeWeaviate) {
			for key, object := range f.objects {
				if len(object.message.GetVectors()) > 0 {
					delete(f.objects, key)
					return
				}
			}
		}},
		{"changed segment", func(f *fakeWeaviate) {
			for _, object := range f.objects {
				if len(object.message.GetVectors()) > 0 {
					object.props["segmentId"] = textValue("another-segment")
					return
				}
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, f, _, _, data := ztAttachReplayed(t)
			g := ztAttachGeneration()
			var objects []projectionObject
			order, bySegment, err := embeddingsBySegment(g, batchOrg, data)
			if err != nil {
				t.Fatal(err)
			}
			for _, segment := range order {
				object, err := s.embeddingObject(g, batchOrg, segment, bySegment[segment])
				if err != nil {
					t.Fatal(err)
				}
				objects = append(objects, object)
			}
			f.mu.Lock()
			test.alter(f)
			f.mu.Unlock()
			tctx, err := tenantContext(ctx, g.Collection, batchOrg, "corpus", g.ID)
			if err != nil {
				t.Fatal(err)
			}
			batched := s.verifyEmbeddingReplay(tctx, objects)
			each := s.verifyBatch(tctx, objects)
			if (batched == nil) != (each == nil) || (batched != nil && batched.Error() != each.Error()) {
				t.Fatalf("batched verification = %v, per-object = %v", batched, each)
			}
		})
	}
}

// Without gRPC, Stage-2 writes its objects and retires superseded ones
// through REST batch requests. Each request body is a slice the request
// owns: later requests never rewrite an earlier body.
func TestZeroTombstoneAttachRESTBodiesAreOwned(t *testing.T) {
	g := ztAttachGeneration()
	f := newFakeWeaviate()
	recorder := &ztAttachBodyRecorder{next: &ztAttachREST{next: f}}
	s := newStore("http://weaviate.invalid", recorder, nil)
	ctx, err := tenantContext(context.Background(), g.Collection, batchOrg, "corpus", g.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		segment := fmt.Sprintf("segment-rest-%d", i)
		data := []content.EmbeddingData{
			ztAttachEmbedding(t, batchOrg, "corpus", "version-rest", ztAttachSpaceA, segment, float32(i+5)),
			ztAttachEmbedding(t, batchOrg, "corpus", "version-rest", ztAttachSpaceB, segment, float32(i+6)),
		}
		order, bySegment, err := embeddingsBySegment(g, batchOrg, data)
		if err != nil {
			t.Fatal(err)
		}
		object, err := s.embeddingObject(g, batchOrg, order[0], bySegment[order[0]])
		if err != nil {
			t.Fatal(err)
		}
		if err := s.insertBatch(ctx, []projectionObject{object}); err != nil {
			t.Fatal(err)
		}
		if err := s.removeObserved(ctx, g.Collection, []string{object.ID}); err != nil {
			t.Fatal(err)
		}
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	paths := map[string]int{}
	for i, body := range recorder.bodies {
		paths[body.path]++
		replay, err := body.reopen()
		if err != nil {
			t.Fatal(err)
		}
		again, err := io.ReadAll(replay)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(again, body.sent) {
			t.Fatalf("request body %d (%s) was rewritten after it was sent", i, body.path)
		}
	}
	if paths["POST /v1/batch/objects"] != 4 || paths["DELETE /v1/batch/objects"] != 4 {
		t.Fatalf("REST bodies by request = %v, want 4 batch inserts and 4 batch deletes", paths)
	}
}

type ztAttachBody struct {
	path   string
	sent   []byte
	reopen func() (io.ReadCloser, error)
}

// ztAttachBodyRecorder keeps a copy of every request body as sent and the
// request's own GetBody, which re-reads the slice the request was built on.
type ztAttachBodyRecorder struct {
	next   http.RoundTripper
	mu     sync.Mutex
	bodies []ztAttachBody
}

func (r *ztAttachBodyRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.GetBody != nil && !strings.HasPrefix(req.URL.Path, "/v1/schema") {
		sent, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if len(sent) > 0 {
			r.mu.Lock()
			r.bodies = append(r.bodies, ztAttachBody{path: req.Method + " " + req.URL.Path, sent: bytes.Clone(sent), reopen: req.GetBody})
			r.mu.Unlock()
		}
		req.Body = io.NopCloser(bytes.NewReader(sent))
		if req.Method == http.MethodPost && req.URL.Path == "/v1/batch/objects" {
			return ztAttachBatchInsertReply(req, sent)
		}
	}
	return r.next.RoundTrip(req)
}

// ztAttachBatchInsertReply acknowledges every object of a REST batch insert,
// as Weaviate does when the batch succeeds.
func ztAttachBatchInsertReply(req *http.Request, sent []byte) (*http.Response, error) {
	var batch struct {
		Objects []struct {
			ID string `json:"id"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(sent, &batch); err != nil {
		return nil, err
	}
	results := make([]map[string]any, len(batch.Objects))
	for i, object := range batch.Objects {
		results[i] = map[string]any{"id": object.ID, "result": map[string]any{"status": "SUCCESS"}}
	}
	raw, err := json.Marshal(results)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header), Request: req}, nil
}
