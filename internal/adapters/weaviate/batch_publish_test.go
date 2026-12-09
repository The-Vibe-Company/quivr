package weaviate

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// fakeWeaviate keeps the objects written through gRPC batches and serves the
// filtered reads, object reads and deletes the projection issues, so a test
// can compare the objects two publication paths leave behind and count the
// requests each needs. Schema calls are answered and not counted.
type fakeWeaviate struct {
	pb.WeaviateClient
	mu          sync.Mutex
	objects     map[string]*fakeObject
	clock       int64
	deleted     int
	deleteCalls int
	deleteCap   int
	capMatches  bool
	deleteErr   error
	// beforeSearch, when set, runs before each read with its 1-based count
	// since the last reset and fails the read with a non-nil error.
	beforeSearch func(n int) error
	searches     int
	batches      int
	rest         map[string]int
	// vectorGets counts object reads that asked for vector payloads.
	vectorGets int
}

type fakeObject struct {
	message *pb.BatchObject
	props   map[string]*pb.Value
	created int64
}

func newFakeWeaviate() *fakeWeaviate {
	return &fakeWeaviate{objects: map[string]*fakeObject{}, rest: map[string]int{}}
}

func (f *fakeWeaviate) store() *Store {
	s := newStore("http://weaviate.invalid", f, nil)
	s.grpc = f
	return s
}

func (f *fakeWeaviate) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches, f.batches, f.deleteCalls, f.vectorGets = 0, 0, 0, 0
	clear(f.rest)
}

func (f *fakeWeaviate) grpcCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searches + f.batches + f.deleteCalls
}

func (f *fakeWeaviate) restCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, count := range f.rest {
		n += count
	}
	return n
}

func fakeKey(tenant, id string) string { return tenant + "/" + id }

func textValue(v string) *pb.Value { return &pb.Value{Kind: &pb.Value_TextValue{TextValue: v}} }

func textList(values []string) *pb.Value {
	return &pb.Value{Kind: &pb.Value_ListValue{ListValue: &pb.ListValue{Kind: &pb.ListValue_TextValues{TextValues: &pb.TextValues{Values: values}}}}}
}

// storedProperties converts written properties to the typed values a read
// returns: integer properties as integers, text arrays as text lists.
func storedProperties(object *pb.BatchObject) map[string]*pb.Value {
	props := map[string]*pb.Value{}
	for name, value := range object.GetProperties().GetNonRefProperties().GetFields() {
		switch kind := value.GetKind().(type) {
		case *structpb.Value_StringValue:
			props[name] = textValue(kind.StringValue)
		case *structpb.Value_BoolValue:
			props[name] = &pb.Value{Kind: &pb.Value_BoolValue{BoolValue: kind.BoolValue}}
		case *structpb.Value_NumberValue:
			if name == embeddingRevision {
				props[name] = &pb.Value{Kind: &pb.Value_IntValue{IntValue: int64(kind.NumberValue)}}
			} else {
				props[name] = &pb.Value{Kind: &pb.Value_NumberValue{NumberValue: kind.NumberValue}}
			}
		}
	}
	for _, list := range object.GetProperties().GetTextArrayProperties() {
		props[list.GetPropName()] = textList(list.GetValues())
	}
	return props
}

func (f *fakeWeaviate) BatchObjects(_ context.Context, req *pb.BatchObjectsRequest, _ ...grpc.CallOption) (*pb.BatchObjectsReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.batches++
	for _, object := range req.GetObjects() {
		key := fakeKey(object.GetTenant(), object.GetUuid())
		f.clock++
		created := f.clock
		if old, ok := f.objects[key]; ok {
			created = old.created
		}
		f.objects[key] = &fakeObject{message: proto.Clone(object).(*pb.BatchObject), props: storedProperties(object), created: created}
	}
	return &pb.BatchObjectsReply{}, nil
}

func (f *fakeWeaviate) BatchDelete(_ context.Context, req *pb.BatchDeleteRequest, _ ...grpc.CallOption) (*pb.BatchDeleteReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	capacity := f.deleteCap
	if capacity == 0 {
		capacity = 10000
	}
	limit := int64(capacity)
	reply := &pb.BatchDeleteReply{Limit: &limit}
	for key, object := range f.objects {
		if object.message.GetCollection() != req.GetCollection() || object.message.GetTenant() != req.GetTenant() || !object.matches(req.GetFilters()) {
			continue
		}
		reply.Matches++
		if reply.Successful < limit {
			delete(f.objects, key)
			f.deleted++
			reply.Successful++
		}
	}
	if f.capMatches {
		reply.Matches = min(reply.Matches, limit)
	}
	return reply, nil
}

func propertyText(value *pb.Value) []string {
	if text, ok := value.GetKind().(*pb.Value_TextValue); ok {
		return []string{text.TextValue}
	}
	return value.GetListValue().GetTextValues().GetValues()
}

func (o *fakeObject) matches(where *pb.Filters) bool {
	if where == nil {
		return true
	}
	switch where.GetOperator() {
	case pb.Filters_OPERATOR_AND:
		for _, child := range where.GetFilters() {
			if !o.matches(child) {
				return false
			}
		}
		return true
	case pb.Filters_OPERATOR_OR:
		for _, child := range where.GetFilters() {
			if o.matches(child) {
				return true
			}
		}
		return false
	}
	field := where.GetTarget().GetProperty()
	values := propertyText(o.props[field])
	if field == "_id" {
		values = []string{o.message.GetUuid()}
	}
	switch where.GetOperator() {
	case pb.Filters_OPERATOR_EQUAL:
		return slices.Contains(values, where.GetValueText())
	case pb.Filters_OPERATOR_NOT_EQUAL:
		return !slices.Contains(values, where.GetValueText())
	case pb.Filters_OPERATOR_CONTAINS_ANY:
		return slices.ContainsFunc(values, func(v string) bool { return slices.Contains(where.GetValueTextArray().GetValues(), v) })
	}
	panic("fake weaviate: unsupported filter " + where.GetOperator().String())
}

// The multi-tenant collection stores route identities without indexing them.
func unindexedTenantFilter(where *pb.Filters) bool {
	switch where.GetTarget().GetProperty() {
	case "organization", "corpusId", "generationId":
		return true
	}
	return slices.ContainsFunc(where.GetFilters(), unindexedTenantFilter)
}

func (f *fakeWeaviate) Search(_ context.Context, req *pb.SearchRequest, _ ...grpc.CallOption) (*pb.SearchReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches++
	if f.beforeSearch != nil {
		if err := f.beforeSearch(f.searches); err != nil {
			return nil, err
		}
	}
	if req.GetCollection() == InitialCollection && unindexedTenantFilter(req.GetFilters()) {
		return nil, status.Error(codes.InvalidArgument, "tenant route property is not filterable")
	}
	prefix := fakeKey(req.GetTenant(), "")
	var hits []*fakeObject
	for key, object := range f.objects {
		if strings.HasPrefix(key, prefix) && object.message.GetCollection() == req.GetCollection() && object.matches(req.GetFilters()) {
			hits = append(hits, object)
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].message.GetUuid() < hits[j].message.GetUuid() })
	if sorts := req.GetSortBy(); len(sorts) > 0 {
		field, ascending := sorts[0].GetPath()[0], sorts[0].GetAscending()
		sort.SliceStable(hits, func(i, j int) bool {
			a, b := hits[i].props[field].GetIntValue(), hits[j].props[field].GetIntValue()
			return (a < b) == ascending && a != b
		})
	}
	if limit := int(req.GetLimit()); len(hits) > limit {
		hits = hits[:limit]
	}
	reply := &pb.SearchReply{}
	for _, object := range hits {
		props := map[string]*pb.Value{}
		if req.GetProperties().GetReturnAllNonrefProperties() {
			props = object.props
		} else {
			for _, name := range req.GetProperties().GetNonRefProperties() {
				if value, ok := object.props[name]; ok {
					props[name] = value
				}
			}
		}
		reply.Results = append(reply.Results, &pb.SearchResult{
			Metadata:   &pb.MetadataResult{Id: object.message.GetUuid(), CreationTimeUnix: object.created},
			Properties: &pb.PropertiesResult{NonRefProps: &pb.Properties{Fields: props}},
		})
	}
	return reply, nil
}

func jsonValue(value *pb.Value) any {
	converted, _ := protoValue(value)
	return converted
}

func (f *fakeWeaviate) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(code int, body any) (*http.Response, error) {
		raw, _ := json.Marshal(body)
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header), Request: r}, nil
	}
	if strings.HasPrefix(r.URL.Path, "/v1/schema") {
		return reply(http.StatusOK, map[string]any{"properties": []any{}, "vectorConfig": map[string]any{}})
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	tenant := r.URL.Query().Get("tenant")
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/objects/"):
		f.rest["get"]++
		withVectors := strings.Contains(r.URL.Query().Get("include"), "vector")
		if withVectors {
			f.vectorGets++
		}
		id := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		object, ok := f.objects[fakeKey(tenant, id)]
		if !ok {
			return reply(http.StatusNotFound, nil)
		}
		props := map[string]any{}
		for name, value := range object.props {
			props[name] = jsonValue(value)
		}
		if !withVectors {
			// Weaviate returns vectors only when include=vector is requested.
			return reply(http.StatusOK, map[string]any{"properties": props})
		}
		vectors := map[string][]float32{}
		for _, vector := range object.message.GetVectors() {
			raw := vector.GetVectorBytes()
			decoded := make([]float32, len(raw)/4)
			for i := range decoded {
				decoded[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
			}
			vectors[vector.GetName()] = decoded
		}
		return reply(http.StatusOK, map[string]any{"properties": props, "vectors": vectors})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/objects/"):
		f.rest["delete"]++
		key := fakeKey(tenant, r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:])
		if _, ok := f.objects[key]; !ok {
			return reply(http.StatusNotFound, nil)
		}
		delete(f.objects, key)
		f.deleted++
		return reply(http.StatusNoContent, nil)
	case r.Method == http.MethodDelete && r.URL.Path == "/v1/batch/objects":
		f.rest["batch-delete"]++
		var body struct {
			Match struct {
				Class string
				Where struct {
					Operator       string
					Path           []string
					ValueTextArray []string
				}
			}
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil || body.Match.Where.Operator != "ContainsAny" || !slices.Equal(body.Match.Where.Path, []string{"id"}) {
			return reply(http.StatusBadRequest, nil)
		}
		matched := 0
		for _, id := range body.Match.Where.ValueTextArray {
			key := fakeKey(tenant, id)
			if object, ok := f.objects[key]; ok && object.message.GetCollection() == body.Match.Class {
				delete(f.objects, key)
				f.deleted++
				matched++
			}
		}
		return reply(http.StatusOK, map[string]any{"results": map[string]any{"matches": matched, "limit": 10000, "successful": matched, "failed": 0}})
	}
	f.rest[r.Method+" "+r.URL.Path]++
	return reply(http.StatusOK, map[string]any{})
}

// snapshot encodes every stored object deterministically, by identity.
// Repeated fields built from map iteration are sorted first.
func (f *fakeWeaviate) snapshot(t testing.TB) map[string]string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.objects))
	for key, object := range f.objects {
		message := proto.Clone(object.message).(*pb.BatchObject)
		props := message.GetProperties()
		sort.Slice(props.TextArrayProperties, func(i, j int) bool {
			return props.TextArrayProperties[i].GetPropName() < props.TextArrayProperties[j].GetPropName()
		})
		sort.Strings(props.EmptyListProps)
		sort.Slice(message.Vectors, func(i, j int) bool { return message.Vectors[i].GetName() < message.Vectors[j].GetName() })
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		out[key] = string(raw)
	}
	return out
}

func sameSnapshots(t *testing.T, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("stored objects=%d, want %d", len(got), len(want))
	}
	for key, raw := range want {
		if got[key] != raw {
			t.Fatalf("object %s differs from per-document publication", key)
		}
	}
}

func (f *fakeWeaviate) kinds() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for _, object := range f.objects {
		kind := object.props[itemKind].GetTextValue()
		if len(object.message.GetVectors()) > 0 {
			kind += "+vectors"
		}
		out[kind]++
	}
	return out
}

const batchOrg = "organization"

func batchGeneration(unified bool) content.Generation {
	return content.Generation{ID: "generation", Collection: "BatchDocuments", SpaceID: "space", ItemKeywordsProjected: unified}
}

// batchDocuments builds n documents of the given number of segments, every
// segment with a vector scaled by shift, and record ACLs on every other one.
func batchDocuments(tb testing.TB, g content.Generation, n, segments, dims int, shift float32) []retrieval.DocumentProjection {
	tb.Helper()
	docs := make([]retrieval.DocumentProjection, n)
	for i := range docs {
		v := content.Version{ID: fmt.Sprintf("version-%03d", i), RecordID: fmt.Sprintf("record-%03d", i)}
		if i%2 == 0 {
			v.RecordACL = []string{"principal-a", "principal-b"}
		}
		seg := content.Segmentation{ID: fmt.Sprintf("segmentation-%03d", i), VersionID: v.ID, Recipe: "fixed"}
		d := retrieval.DocumentProjection{Namespace: "namespace", Version: v}
		for j := range segments {
			id := fmt.Sprintf("segment-%03d-%d", i, j)
			seg.Segments = append(seg.Segments, content.Segment{ID: id, Text: fmt.Sprintf("passage %d of document %d", j, i), Title: "Title"})
			vector := make([]float32, dims)
			for k := range vector {
				vector[k] = shift * float32(i*segments+j+1) / float32(k+1)
			}
			raw, err := content.VectorBytes(vector)
			if err != nil {
				tb.Fatal(err)
			}
			d.Embeddings = append(d.Embeddings, content.EmbeddingData{Vector: vector, Artifact: content.Embedding{
				Organization: batchOrg, CorpusID: "corpus", SpaceID: g.SpaceID, SegmentID: id, Payload: content.Blob{SHA256: content.Hash(raw)},
			}})
		}
		d.Segmentation = seg
		docs[i] = d
	}
	return docs
}

// publishEach is the per-document path rebuild takes today.
func publishEach(ctx context.Context, s *Store, g content.Generation, docs []retrieval.DocumentProjection) error {
	for _, d := range docs {
		if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
			return err
		}
		if len(d.Embeddings) > 0 {
			if err := s.PublishEmbeddings(ctx, g, batchOrg, d.Embeddings); err != nil {
				return err
			}
		}
	}
	return nil
}

// Fifty documents of two segments land in one identity lookup and one gRPC
// insert, leave exactly the objects the per-document path leaves, and never
// write, read back or retire a seed.
func TestPublishDocumentsMatchesPerDocumentPublication(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 50, 2, 8, 1)

	reference := newFakeWeaviate()
	if err := publishEach(ctx, reference.store(), g, docs); err != nil {
		t.Fatal(err)
	}
	batched := newFakeWeaviate()
	if err := batched.store().PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
		t.Fatal(err)
	}
	if got := batched.grpcCalls(); got > 2 {
		t.Fatalf("batched gRPC calls=%d, want at most 2", got)
	}
	if batched.searches != 1 || batched.batches != 1 || batched.restCalls() != 0 {
		t.Fatalf("batched searches=%d batches=%d rest=%v, want 1 lookup, 1 insert and no object request", batched.searches, batched.batches, batched.rest)
	}
	if got := reference.grpcCalls() + reference.restCalls(); got < 300 {
		t.Fatalf("per-document requests=%d, want the ~7 per document this replaces", got)
	}
	sameSnapshots(t, batched.snapshot(t), reference.snapshot(t))
	if kinds := batched.kinds(); kinds["segment+vectors"] != 100 || kinds["item"] != 50 || len(kinds) != 2 {
		t.Fatalf("stored kinds=%v, want 100 enriched segments and 50 items", kinds)
	}
}

// Two hundred documents of two segments (600 objects) exceed the 250-object
// gRPC insert chunk bound, land in three gRPC inserts and two lookups with zero
// REST calls, and leave byte-identical objects to per-document publication.
func TestPublishDocumentsGRPCChunksAt250Objects(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 200, 2, 8, 1)

	reference := newFakeWeaviate()
	if err := publishEach(ctx, reference.store(), g, docs); err != nil {
		t.Fatal(err)
	}
	batched := newFakeWeaviate()
	if err := batched.store().PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
		t.Fatal(err)
	}
	if batched.batches != 3 || batched.searches != 2 || batched.restCalls() != 0 {
		t.Fatalf("200 docs (600 objects): searches=%d batches=%d rest=%v, want 2 lookups, 3 inserts and 0 REST calls", batched.searches, batched.batches, batched.rest)
	}
	sameSnapshots(t, batched.snapshot(t), reference.snapshot(t))
}

// A replay over either path's result verifies the objects in place and writes
// nothing; a replay over seeds or an older snapshot reconciles through the
// per-document path, which retires them under the revision rules.
func TestPublishDocumentsReplayReconciles(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 6, 2, 4, 1)

	t.Run("exact replay", func(t *testing.T) {
		docs := batchDocuments(t, g, 84, 2, 4, 1)
		for name, first := range map[string]func(*Store) error{
			"batched":      func(s *Store) error { return s.PublishDocuments(ctx, g, batchOrg, "corpus", docs) },
			"per-document": func(s *Store) error { return publishEach(ctx, s, g, docs) },
		} {
			f := newFakeWeaviate()
			s := f.store()
			if err := first(s); err != nil {
				t.Fatal(err)
			}
			before := f.snapshot(t)
			f.reset()
			s.grpc = replayBenchmarkTransport{fakeWeaviate: f}
			if err := s.PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
				t.Fatal(err)
			}
			if f.searches != 3 || f.batches != 0 || f.restCalls() != 0 {
				t.Fatalf("%s replay of 252 objects: searches=%d batches=%d rest=%v, want one lookup, two verification searches and no writes or REST reads", name, f.searches, f.batches, f.rest)
			}
			sameSnapshots(t, f.snapshot(t), before)
		}
	})

	t.Run("verification fallback", func(t *testing.T) {
		for _, test := range []struct {
			name  string
			alter func(*fakeWeaviate, *fakeObject)
			want  string
		}{
			{"unavailable search", func(f *fakeWeaviate, _ *fakeObject) {
				f.beforeSearch = func(n int) error {
					if n == 2 {
						return status.Error(codes.Unavailable, "verification unavailable")
					}
					return nil
				}
			}, ""},
			{"changed ACL", func(_ *fakeWeaviate, object *fakeObject) {
				object.props[recordACLProperty] = textList([]string{"different-principal"})
			}, "unified segment projection mismatch"},
			{"changed vector", func(_ *fakeWeaviate, object *fakeObject) {
				object.message.GetVectors()[0].GetVectorBytes()[0] ^= 1
			}, "embedding projection verification failed"},
		} {
			t.Run(test.name, func(t *testing.T) {
				f := newFakeWeaviate()
				s := f.store()
				if err := s.PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
					t.Fatal(err)
				}
				segment := docs[0].Segmentation.Segments[0].ID
				for _, object := range f.objects {
					if object.props["segmentId"].GetTextValue() == segment {
						test.alter(f, object)
						break
					}
				}
				f.reset()
				s.grpc = replayBenchmarkTransport{fakeWeaviate: f}
				err := s.PublishDocuments(ctx, g, batchOrg, "corpus", docs)
				if (test.want == "" && err != nil) || (test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want))) {
					t.Fatalf("replay error = %v, want %q", err, test.want)
				}
				if f.rest["get"] == 0 || f.batches != 0 {
					t.Fatalf("REST requests=%v, writes=%d, want identity reads and no writes", f.rest, f.batches)
				}
			})
		}
	})

	t.Run("seeds and older snapshots", func(t *testing.T) {
		reembedded := batchDocuments(t, g, 6, 2, 4, 2)
		reference, batched := newFakeWeaviate(), newFakeWeaviate()
		rs, bs := reference.store(), batched.store()
		// Documents 0-1 hold only seeds, as Publish leaves them before its
		// embeddings; documents 2-3 hold an older embedding snapshot.
		for _, s := range []*Store{rs, bs} {
			for _, d := range docs[:2] {
				if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := publishEach(ctx, rs, g, docs[2:4]); err != nil {
			t.Fatal(err)
		}
		if err := bs.PublishDocuments(ctx, g, batchOrg, "corpus", docs[2:4]); err != nil {
			t.Fatal(err)
		}
		if err := publishEach(ctx, rs, g, reembedded); err != nil {
			t.Fatal(err)
		}
		if err := bs.PublishDocuments(ctx, g, batchOrg, "corpus", reembedded); err != nil {
			t.Fatal(err)
		}
		sameSnapshots(t, batched.snapshot(t), reference.snapshot(t))
		if kinds := batched.kinds(); kinds["segment+vectors"] != 12 || kinds["item"] != 6 || len(kinds) != 2 {
			t.Fatalf("stored kinds=%v, want no seed or superseded snapshot left", kinds)
		}
		// Only documents 2-3 replaced a snapshot; the others were enriched once.
		for key, object := range batched.objects {
			want := int64(0)
			if segment := object.props["segmentId"].GetTextValue(); strings.HasPrefix(segment, "segment-002-") || strings.HasPrefix(segment, "segment-003-") {
				want = 1
			}
			if revision := object.props[embeddingRevision].GetIntValue(); revision != want {
				t.Fatalf("object %s revision=%d, want %d", key, revision, want)
			}
		}
	})
}

// A generation without item keywords keeps immutable passage anchors beside
// separate embedding objects; the batch writes the same objects.
func TestPublishDocumentsLegacyGeneration(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(false)
	docs := batchDocuments(t, g, 50, 2, 8, 1)
	reference, batched := newFakeWeaviate(), newFakeWeaviate()
	if err := publishEach(ctx, reference.store(), g, docs); err != nil {
		t.Fatal(err)
	}
	s := batched.store()
	if err := s.PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
		t.Fatal(err)
	}
	sameSnapshots(t, batched.snapshot(t), reference.snapshot(t))
	if kinds := batched.kinds(); kinds[""] != 100 || kinds["+vectors"] != 100 {
		t.Fatalf("stored kinds=%v, want 100 anchors and 100 embedding objects", kinds)
	}
	if calls, per := batched.grpcCalls()+batched.restCalls(), reference.grpcCalls()+reference.restCalls(); calls*10 > per {
		t.Fatalf("batched requests=%d, per-document=%d, want a tenth or less", calls, per)
	}
	before := batched.snapshot(t)
	if err := s.PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
		t.Fatal(err)
	}
	sameSnapshots(t, batched.snapshot(t), before)
}

// Backfill embeddings of many documents share one inventory, anchor read,
// insert and seed retirement per chunk, and a document whose objects are gone
// fails alone.
func TestPublishEmbeddingsBatchCoalescesDocuments(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(t, g, 50, 2, 8, 1)
	data := make([][]content.EmbeddingData, len(docs))
	for i, d := range docs {
		data[i] = d.Embeddings
	}
	reference, batched := newFakeWeaviate(), newFakeWeaviate()
	rs, bs := reference.store(), batched.store()
	for _, s := range []*Store{rs, bs} {
		for _, d := range docs[1:] {
			if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
				t.Fatal(err)
			}
		}
	}
	reference.reset()
	batched.reset()
	for _, d := range data[1:] {
		if err := rs.PublishEmbeddings(ctx, g, batchOrg, d); err != nil {
			t.Fatal(err)
		}
	}
	errs := bs.PublishEmbeddingsBatch(ctx, g, batchOrg, data)
	if !errors.Is(errs[0], retrieval.ErrProjectionMissing) {
		t.Fatalf("unpublished document error=%v, want ErrProjectionMissing", errs[0])
	}
	for i, err := range errs[1:] {
		if err != nil {
			t.Fatalf("document %d: %v", i+1, err)
		}
	}
	sameSnapshots(t, batched.snapshot(t), reference.snapshot(t))
	if kinds := batched.kinds(); kinds["segment+vectors"] != 98 || kinds["item"] != 49 || len(kinds) != 2 {
		t.Fatalf("stored kinds=%v, want every seed retired", kinds)
	}
	// The chunk that met the missing document is attributed per document;
	// the rest is shared.
	if per, got := reference.grpcCalls()+reference.restCalls(), batched.grpcCalls()+batched.restCalls(); got*2 > per {
		t.Fatalf("batched requests=%d, per-document=%d, want half or less", got, per)
	}
	reference.reset()
	batched.reset()
	if errs := bs.PublishEmbeddingsBatch(ctx, g, batchOrg, data[1:]); slices.ContainsFunc(errs, func(err error) bool { return err != nil }) {
		t.Fatalf("replay errors=%v", errs)
	}
	if batched.batches != 0 || batched.restCalls() != 98 {
		t.Fatalf("replay batches=%d rest=%v, want only verification reads", batched.batches, batched.rest)
	}
}

type interruptedEmbeddingWrites struct {
	*fakeWeaviate
	started      chan struct{}
	release      chan struct{}
	rejectSecond bool
}

func (w *interruptedEmbeddingWrites) BatchObjects(ctx context.Context, req *pb.BatchObjectsRequest, opts ...grpc.CallOption) (*pb.BatchObjectsReply, error) {
	size := len(req.GetObjects())
	w.started <- struct{}{}
	if size < embeddingBatch {
		if w.rejectSecond {
			return nil, status.Error(codes.PermissionDenied, "write rejected")
		}
		<-ctx.Done()
		return nil, status.Error(codes.Canceled, "context canceled")
	}
	select {
	case <-ctx.Done():
		return nil, status.Error(codes.Canceled, "context canceled")
	case <-w.release:
		return w.fakeWeaviate.BatchObjects(ctx, req, opts...)
	}
}

// Independent chunks can write together. Cancellation keeps completed
// documents and takes precedence over later errors for a split document.
func TestPublishEmbeddingsBatchCancellationKeepsCompletedDocuments(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rejectSecond bool
	}{
		{name: "later chunk interrupted"},
		{name: "earlier chunk interrupted", rejectSecond: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := batchGeneration(true)
				// The first chunk holds documents 0–82 and one segment of document 83.
				docs := batchDocuments(t, g, 90, 3, 4, 1)
				data := make([][]content.EmbeddingData, len(docs))
				f := newFakeWeaviate()
				s := f.store()
				for i, d := range docs {
					data[i] = d.Embeddings
					if err := s.Publish(t.Context(), g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
						t.Fatal(err)
					}
				}
				w := &interruptedEmbeddingWrites{
					fakeWeaviate: f, started: make(chan struct{}, 2),
					release: make(chan struct{}), rejectSecond: tc.rejectSecond,
				}
				s.grpc = w
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan []error, 1)
				go func() { done <- s.PublishEmbeddingsBatch(ctx, g, batchOrg, data) }()

				synctest.Wait()
				if started := len(w.started); started != 2 {
					t.Fatalf("chunks writing concurrently=%d, want 2", started)
				}
				if !tc.rejectSecond {
					close(w.release)
					synctest.Wait()
				}
				cancel()
				errs := <-done
				if tc.rejectSecond {
					if !errors.Is(errs[83], context.Canceled) {
						t.Fatalf("split document error=%v, want context.Canceled", errs[83])
					}
					if errs[84] == nil || errors.Is(errs[84], context.Canceled) {
						t.Fatalf("rejected document error=%v, want its settled write error", errs[84])
					}
					return
				}
				for i, err := range errs {
					if i < 83 && err != nil {
						t.Fatalf("completed document %d error=%v, want nil", i, err)
					}
					if i >= 83 && !errors.Is(err, context.Canceled) {
						t.Fatalf("interrupted document %d error=%v, want context.Canceled", i, err)
					}
				}
				if kinds := f.kinds(); kinds["segment+vectors"] != 250 {
					t.Fatalf("stored kinds=%v, want the first chunk's 250 segments enriched", kinds)
				}
			})
		})
	}
}

// blockingWrites holds every batch write until released and records how many
// of each work class are in flight.
type blockingWrites struct {
	pb.WeaviateClient
	release  chan struct{}
	mu       sync.Mutex
	inFlight map[string]int
	peak     map[string]int
	sent     int
}

func (f *blockingWrites) BatchObjects(ctx context.Context, _ *pb.BatchObjectsRequest, _ ...grpc.CallOption) (*pb.BatchObjectsReply, error) {
	class := workqueue.Class(ctx)
	f.mu.Lock()
	f.sent++
	f.inFlight[class]++
	f.peak[class] = max(f.peak[class], f.inFlight[class])
	f.mu.Unlock()
	<-f.release
	f.mu.Lock()
	f.inFlight[class]--
	f.mu.Unlock()
	return &pb.BatchObjectsReply{}, nil
}

func (f *blockingWrites) Search(context.Context, *pb.SearchRequest, ...grpc.CallOption) (*pb.SearchReply, error) {
	return &pb.SearchReply{}, nil
}

func (f *blockingWrites) count(class string) (inFlight, sent int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inFlight[class], f.sent
}

// Bulk writes beyond the cap wait without sending, and give up with their
// context; live writes and reads pass a saturated bulk class.
func TestBulkWritesAreAdmittedSeparatelyFromLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &blockingWrites{release: make(chan struct{}), inFlight: map[string]int{}, peak: map[string]int{}}
		s := writeStore(&objectREST{}, nil)
		s.grpc = client
		s.Client.Timeout = 0
		objects := writeObjects(1, 4)
		bulk := workqueue.WithClass(context.Background(), workqueue.Bulk)
		var wg sync.WaitGroup
		errs := make(chan error, 3*bulkWriteConcurrency)
		for range 2 * bulkWriteConcurrency {
			wg.Go(func() { errs <- s.insertBatch(bulk, slices.Clone(objects)) })
		}
		synctest.Wait()
		if inFlight, _ := client.count(workqueue.Bulk); inFlight != bulkWriteConcurrency {
			t.Fatalf("bulk writes in flight=%d, want %d", inFlight, bulkWriteConcurrency)
		}

		wg.Go(func() { errs <- s.insertBatch(context.Background(), slices.Clone(objects)) })
		synctest.Wait()
		if inFlight, _ := client.count(workqueue.Live); inFlight != 1 {
			t.Fatalf("live writes in flight=%d, want 1 beside saturated bulk writes", inFlight)
		}
		if _, err := s.projectionRows(context.Background(), "WriteObjects", filter{}, 1, searchOrder{}, nil, false); err != nil {
			t.Fatalf("live read during saturated bulk writes: %v", err)
		}

		waiting, cancel := context.WithCancel(bulk)
		wg.Go(func() { errs <- s.insertBatch(waiting, slices.Clone(objects)) })
		synctest.Wait()
		_, sent := client.count(workqueue.Bulk)
		cancel()
		synctest.Wait()
		if _, after := client.count(workqueue.Bulk); after != sent {
			t.Fatalf("a cancelled bulk write was sent")
		}
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled bulk write error=%v, want context.Canceled", err)
		}

		close(client.release)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if client.peak[workqueue.Bulk] != bulkWriteConcurrency || client.sent != 2*bulkWriteConcurrency+1 {
			t.Fatalf("bulk peak=%d sent=%d, want peak %d and every admitted write sent", client.peak[workqueue.Bulk], client.sent, bulkWriteConcurrency)
		}
	})
}

// BenchmarkPublishDocuments compares rebuild publication of 50 documents of
// two 768-dimension segments one document at a time and batched. The fake
// answers in memory, so requests/op carries the network cost.
func BenchmarkPublishDocuments(b *testing.B) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(b, g, 50, 2, 768, 1)
	for _, bench := range []struct {
		name    string
		publish func(*Store) error
	}{
		{"per-document", func(s *Store) error { return publishEach(ctx, s, g, docs) }},
		{"batched", func(s *Store) error { return s.PublishDocuments(ctx, g, batchOrg, "corpus", docs) }},
	} {
		b.Run(bench.name, func(b *testing.B) {
			f := newFakeWeaviate()
			s := f.store()
			var grpcCalls, restCalls int
			b.ReportAllocs()
			for b.Loop() {
				f.mu.Lock()
				clear(f.objects)
				f.mu.Unlock()
				f.reset()
				if err := bench.publish(s); err != nil {
					b.Fatal(err)
				}
				grpcCalls += f.grpcCalls()
				restCalls += f.restCalls()
			}
			b.ReportMetric(float64(grpcCalls)/float64(b.N), "grpc-calls/op")
			b.ReportMetric(float64(restCalls)/float64(b.N), "rest-calls/op")
			documents := float64(b.N * len(docs))
			b.ReportMetric(float64(f.clock)/documents, "objects-written/doc")
			b.ReportMetric(float64(f.deleted)/documents, "objects-deleted/doc")
		})
	}
}

type savedMetadata struct {
	mu       sync.Mutex
	versions []string
}

func (m *savedMetadata) SaveProjectionMetadata(_ context.Context, _, versionID, _ string, _ map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.versions = append(m.versions, versionID)
	return nil
}

// projectionOnly hides the Store's batch capabilities.
type projectionOnly struct{ retrieval.Projection }

// The metadata wrapper batches through a capable projection, falls back to
// one document at a time otherwise, and records catalog metadata per document
// on both paths.
func TestMetadataProjectionPublishesDocuments(t *testing.T) {
	ctx := context.Background()
	g := batchGeneration(true)
	g.MetadataProjected = true
	docs := batchDocuments(t, g, 4, 2, 4, 1)
	reference := newFakeWeaviate()
	if err := publishEach(ctx, reference.store(), g, docs); err != nil {
		t.Fatal(err)
	}
	for name, wrap := range map[string]func(*Store) retrieval.Projection{
		"batched":      func(s *Store) retrieval.Projection { return s },
		"per-document": func(s *Store) retrieval.Projection { return projectionOnly{s} },
	} {
		f := newFakeWeaviate()
		saved := &savedMetadata{}
		p := retrieval.MetadataProjection{Projection: wrap(f.store()), Metadata: saved}
		if err := retrieval.PublishDocuments(ctx, p, g, batchOrg, "corpus", docs); err != nil {
			t.Fatal(err)
		}
		if want := []string{"version-000", "version-001", "version-002", "version-003"}; !slices.Equal(saved.versions, want) {
			t.Fatalf("%s: saved metadata for %v, want %v", name, saved.versions, want)
		}
		if batched := f.batches == 1; batched != (name == "batched") {
			t.Fatalf("%s: inserts=%d", name, f.batches)
		}
		sameSnapshots(t, f.snapshot(t), reference.snapshot(t))
	}
}

// BenchmarkPublishEmbeddingsBatch compares backfill enrichment of 50 seeded
// documents of two 768-dimension segments one document at a time and batched.
func BenchmarkPublishEmbeddingsBatch(b *testing.B) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(b, g, 50, 2, 768, 1)
	data := make([][]content.EmbeddingData, len(docs))
	for i, d := range docs {
		data[i] = d.Embeddings
	}
	for _, bench := range []struct {
		name    string
		publish func(*Store) error
	}{
		{"per-document", func(s *Store) error {
			for _, d := range data {
				if err := s.PublishEmbeddings(ctx, g, batchOrg, d); err != nil {
					return err
				}
			}
			return nil
		}},
		{"batched", func(s *Store) error { return errors.Join(s.PublishEmbeddingsBatch(ctx, g, batchOrg, data)...) }},
	} {
		b.Run(bench.name, func(b *testing.B) {
			f := newFakeWeaviate()
			s := f.store()
			var grpcCalls, restCalls int
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				f.mu.Lock()
				clear(f.objects)
				f.mu.Unlock()
				for _, d := range docs {
					if err := s.Publish(ctx, g, batchOrg, "corpus", d.Namespace, d.Version, d.Segmentation); err != nil {
						b.Fatal(err)
					}
				}
				f.reset()
				b.StartTimer()
				if err := bench.publish(s); err != nil {
					b.Fatal(err)
				}
				grpcCalls += f.grpcCalls()
				restCalls += f.restCalls()
			}
			b.ReportMetric(float64(grpcCalls)/float64(b.N), "grpc-calls/op")
			b.ReportMetric(float64(restCalls)/float64(b.N), "rest-calls/op")
		})
	}
}

// BenchmarkPublishEmbeddingsBatchModeledLatency measures four 250-segment
// chunks with a modeled 1 ms round trip for inventory, anchor reads and writes.
func BenchmarkPublishEmbeddingsBatchModeledLatency(b *testing.B) {
	ctx := context.Background()
	g := batchGeneration(true)
	docs := batchDocuments(b, g, 250, 4, 768, 1)
	data := make([][]content.EmbeddingData, len(docs))
	for i := range docs {
		data[i] = docs[i].Embeddings
		docs[i].Embeddings = nil
	}
	seeded := newFakeWeaviate()
	if err := seeded.store().PublishDocuments(ctx, g, batchOrg, "corpus", docs); err != nil {
		b.Fatal(err)
	}
	f := newFakeWeaviate()
	s := f.store()
	s.grpc = &slowWeaviate{fakeWeaviate: f, slots: make(chan struct{}, 8), rtt: time.Millisecond}
	var calls int
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		clear(f.objects)
		for id, object := range seeded.objects {
			f.objects[id] = object
		}
		f.reset()
		b.StartTimer()
		if err := errors.Join(s.PublishEmbeddingsBatch(ctx, g, batchOrg, data)...); err != nil {
			b.Fatal(err)
		}
		calls += f.grpcCalls()
	}
	b.ReportMetric(float64(calls)/float64(b.N), "grpc-calls/op")
}

// Migrating a search segment from its lexical seed to an embedding snapshot
// must retain the display copy and exact passage text returned by gRPC.
func TestDisplayPayloadSurvivesEmbeddingReplacement(t *testing.T) {
	ctx := t.Context()
	g := batchGeneration(true)
	g.Collection = InitialCollection
	f := newFakeWeaviate()
	store := f.store()
	doc := batchDocuments(t, g, 1, 1, 4, 1)[0]
	doc.Version.Manifest.Parts = []content.Part{{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: "Tidal survey"}}}
	doc.Version.Extensions = content.Extensions{content.CommonMetadataNamespace: {Data: map[string]any{"language": "en"}}}
	doc.Segmentation.Segments[0].PartKey = "body"
	doc.Segmentation.Segments[0].End = 23
	embeddings := doc.Embeddings
	doc.Embeddings = nil
	if err := store.PublishDocuments(ctx, g, batchOrg, "corpus", []retrieval.DocumentProjection{doc}); err != nil {
		t.Fatal(err)
	}
	if err := store.PublishEmbeddings(ctx, g, batchOrg, embeddings); err != nil {
		t.Fatal(err)
	}
	// A legacy lexical leg returns an unversioned candidate. The display
	// lookup still binds the payload to the Version ID of its row.
	cs := []content.Candidate{{SegmentID: "segment-000-0", GenerationID: g.ID}}
	tenant, err := tenantContext(ctx, g.Collection, batchOrg, "corpus", g.ID)
	if err != nil {
		t.Fatal(err)
	}
	store.loadCandidateDisplay(tenant, g.Collection, batchOrg, cs, nil, false)
	c := cs[0]
	d := c.DisplayPayload
	if d == nil || !d.Compact || d.VersionID != "version-000" || c.Text != "passage 0 of document 0" ||
		string(d.CommonMetadata) != `{"language":"en"}` || d.LeadSegmentID != "" {
		t.Fatalf("published display copy missing or changed: candidate=%+v display=%+v", c, d)
	}
}

// A compact hit and its opening passage use the ranked copies when both
// survive. A missing opening passage costs one text-only read, gated by opt-in.
func TestLoadCandidateDisplayFetchesLeadsOnDemand(t *testing.T) {
	g := batchGeneration(true)
	f := newFakeWeaviate()
	store := f.store()
	doc := batchDocuments(t, g, 1, 2, 4, 1)[0]
	doc.Segmentation.Segments[1].Derivation.Ordinal = 1
	if err := store.PublishDocuments(t.Context(), g, batchOrg, "corpus", []retrieval.DocumentProjection{doc}); err != nil {
		t.Fatal(err)
	}
	lead := doc.Segmentation.Segments[0]
	hit := doc.Segmentation.Segments[1]
	leadRow := itemRow{SegmentID: lead.ID, VersionID: doc.Version.ID, GenerationID: g.ID, Text: lead.Text}
	hitRow := itemRow{SegmentID: hit.ID, VersionID: doc.Version.ID, GenerationID: g.ID, Text: hit.Text,
		CompactDisplay: `{"l":"segment-000-0"}`}
	for _, tc := range []struct {
		name             string
		lead, rankedLead bool
		calls            int
		want             string
	}{
		{name: "disabled"},
		{name: "in the result window", lead: true, rankedLead: true, want: lead.Text},
		{name: "outside the result window", lead: true, calls: 1, want: lead.Text},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.reset()
			rows := map[displayRowID]itemRow{displayRowKey(hitRow): hitRow}
			cs := []content.Candidate{hitRow.candidate(false)}
			if tc.rankedLead {
				rows[displayRowKey(leadRow)] = leadRow
				cs = append(cs, leadRow.candidate(false))
			}
			store.loadCandidateDisplay(t.Context(), g.Collection, batchOrg, cs, rows, tc.lead)
			d := cs[0].DisplayPayload
			if d == nil || d.LeadSegmentID != lead.ID || d.LeadText != tc.want || f.searches != tc.calls {
				t.Fatalf("display=%+v, reads=%d, want lead text %q and %d reads", d, f.searches, tc.want, tc.calls)
			}
			if tc.rankedLead {
				opening := cs[1]
				if d := opening.DisplayPayload; d == nil || !d.Compact || d.VersionID != opening.VersionID ||
					d.LeadSegmentID != "" || opening.Text != lead.Text {
					t.Fatalf("opening passage should carry its text for verification: %+v / %+v", opening, d)
				}
			}
		})
	}
}

func TestAnchorPropertyNamesUsesCollectionDisplaySchema(t *testing.T) {
	store := New("http://weaviate.invalid")
	for _, tc := range []struct {
		collection      string
		legacy, compact bool
	}{
		{collection: "CompactOnly", compact: true},
		{collection: "LegacyOnly", legacy: true},
		{collection: "Mixed", legacy: true, compact: true},
		{collection: "NoDisplay"},
	} {
		store.noteDisplaySchema(tc.collection, tc.legacy, tc.compact)
		fields := store.anchorPropertyNames(content.Generation{Collection: tc.collection, ItemKeywordsProjected: true})
		if legacy, compact := slices.Contains(fields, displayPayload), slices.Contains(fields, compactDisplayProperty); legacy != tc.legacy || compact != tc.compact {
			t.Errorf("%s: requested legacy=%t and compact=%t, want legacy=%t and compact=%t", tc.collection, legacy, compact, tc.legacy, tc.compact)
		}
	}
}

// A low server cap can truncate the first seed deletion. Two cleanups
// observing the same IDs must converge without touching the enriched object
// or the same seed IDs belonging to another tenant.
func TestNativeSeedCleanupRespectsCapAndTenant(t *testing.T) {
	for _, tc := range []struct {
		name       string
		capMatches bool
		deleteErr  error
		workers    int
		wantREST   int
	}{
		{name: "concurrent cleanup", workers: 2},
		{name: "capped match count", capMatches: true, workers: 1},
		{name: "unimplemented gRPC fallback", deleteErr: status.Error(codes.Unimplemented, "old server"), workers: 1, wantREST: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newFakeWeaviate()
			fixture.deleteCap = 1
			fixture.capMatches = tc.capMatches
			fixture.deleteErr = tc.deleteErr
			store := fixture.store()
			const collection = InitialCollection
			ctx, err := tenantContext(t.Context(), collection, "org", "corpus", "gen")
			if err != nil {
				t.Fatal(err)
			}
			tenant := tenantFrom(ctx)
			ids := []string{"seed-a", "seed-b", "seed-c"}
			req := &pb.BatchObjectsRequest{}
			for _, id := range ids {
				req.Objects = append(req.Objects,
					&pb.BatchObject{Collection: collection, Tenant: tenant, Uuid: id},
					&pb.BatchObject{Collection: collection, Tenant: "other", Uuid: id})
			}
			req.Objects = append(req.Objects, &pb.BatchObject{Collection: collection, Tenant: tenant, Uuid: "enriched"})
			if _, err := fixture.BatchObjects(ctx, req); err != nil {
				t.Fatal(err)
			}

			var workers sync.WaitGroup
			results := make(chan error, tc.workers)
			for range tc.workers {
				workers.Go(func() { results <- store.removeObserved(ctx, collection, ids) })
			}
			workers.Wait()
			close(results)
			for err := range results {
				if err != nil {
					t.Fatalf("seed cleanup: %v", err)
				}
			}
			if fixture.deleted != len(ids) || fixture.rest["batch-delete"] != tc.wantREST || fixture.restCalls() != tc.wantREST {
				t.Fatalf("deleted %d seeds, REST batch deletes %d, total REST calls %d, want %d seeds and %d REST batch deletes",
					fixture.deleted, fixture.rest["batch-delete"], fixture.restCalls(), len(ids), tc.wantREST)
			}
			for _, id := range ids {
				if fixture.objects[fakeKey(tenant, id)] != nil || fixture.objects[fakeKey("other", id)] == nil {
					t.Fatalf("seed %s was not deleted exclusively from its tenant", id)
				}
			}
			if fixture.objects[fakeKey(tenant, "enriched")] == nil {
				t.Fatal("cleanup deleted enriched winner")
			}
		})
	}
}
