package weaviate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

const (
	subtenantWireOrg    = "org-wire"
	subtenantWireCorpus = "corpus-wire"
	subtenantWireGen    = "generation-wire"
	subtenantWireSpace  = "space-wire"
)

// subtenantWireGeneration is a tenant-backed generation recording shardCount
// on its served space, as a generation built with vector_index.shard_count
// does. shardCount < 0 records no index at all.
func subtenantWireGeneration(shardCount int, item bool) content.Generation {
	g := content.Generation{
		ID: subtenantWireGen, Collection: InitialCollection, SpaceID: subtenantWireSpace,
		ItemKeywordsProjected: item, SpacesProjected: true,
		Spaces: []content.GenerationSpace{{ID: subtenantWireSpace, Metric: "cosine", Role: content.SpaceServed}},
	}
	if shardCount >= 0 {
		g.Spaces[0].Index = &content.VectorIndex{Quantization: content.QuantizationRQ8, ShardCount: shardCount}
	}
	return g
}

func subtenantWireRoute(g content.Generation) retrieval.Route {
	return retrieval.Route{CorpusID: subtenantWireCorpus, Generation: g}
}

func subtenantWireScope() corpus.Scope {
	return corpus.Scope{Organization: subtenantWireOrg, Corpora: []string{subtenantWireCorpus}}
}

// subtenantWireTenantOf is the tenant a Version of a generation lives in.
func subtenantWireTenantOf(shardCount int, versionID string) string {
	if shardCount <= 1 {
		return tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)
	}
	return shardTenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, shardCount, versionShard(versionID, shardCount))
}

// subtenantWireDocuments builds n documents of two segments with vectors
// whose embedding artifacts name their Version, as enrichment records them.
func subtenantWireDocuments(t testing.TB, g content.Generation, n int) []retrieval.DocumentProjection {
	t.Helper()
	docs := make([]retrieval.DocumentProjection, n)
	for i := range docs {
		v := content.Version{ID: fmt.Sprintf("wire-version-%03d", i), RecordID: fmt.Sprintf("wire-record-%03d", i)}
		seg := content.Segmentation{ID: fmt.Sprintf("wire-segmentation-%03d", i), VersionID: v.ID, Recipe: "fixed"}
		d := retrieval.DocumentProjection{Namespace: "namespace", Version: v}
		for j := range 2 {
			id := fmt.Sprintf("wire-segment-%03d-%d", i, j)
			seg.Segments = append(seg.Segments, content.Segment{ID: id, Text: fmt.Sprintf("beacon passage %d of document %d", j, i), Title: "Title"})
			vector := []float32{float32(i + 1), float32(j + 1), 1}
			raw, err := content.VectorBytes(vector)
			if err != nil {
				t.Fatal(err)
			}
			d.Embeddings = append(d.Embeddings, content.EmbeddingData{Vector: vector, Artifact: content.Embedding{
				Organization: subtenantWireOrg, CorpusID: subtenantWireCorpus, VersionID: v.ID, SpaceID: subtenantWireSpace,
				SegmentID: id, Payload: content.Blob{SHA256: content.Hash(raw)},
			}})
		}
		d.Segmentation = seg
		docs[i] = d
	}
	return docs
}

// subtenantWireByUUID encodes a fake's objects without their tenant, keyed
// by UUID, and returns the tenant of each, so two layouts can be compared
// object for object.
func subtenantWireByUUID(t testing.TB, f *fakeWeaviate) (map[string]string, map[string]string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	objects, tenants := map[string]string{}, map[string]string{}
	for _, object := range f.objects {
		message := proto.Clone(object.message).(*pb.BatchObject)
		id, tenant := message.GetUuid(), message.GetTenant()
		if _, dup := objects[id]; dup {
			t.Fatalf("object %s stored in two tenants", id)
		}
		message.Tenant = ""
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
		objects[id], tenants[id] = string(raw), tenant
	}
	return objects, tenants
}

func TestSubtenantWireShardCountDefaultsToOneTenant(t *testing.T) {
	legacy := tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)
	for _, shardCount := range []int{-1, 0, 1} {
		g := subtenantWireGeneration(shardCount, true)
		if got := generationShardCount(g); got != 1 {
			t.Fatalf("shard_count %d: generationShardCount = %d, want 1", shardCount, got)
		}
		ctx, err := versionContext(context.Background(), g, subtenantWireOrg, subtenantWireCorpus, "any-version")
		if err != nil || tenantFrom(ctx) != legacy {
			t.Fatalf("shard_count %d: version tenant %q, %v; want legacy %q", shardCount, tenantFrom(ctx), err, legacy)
		}
		names := allShardTenantNames(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, generationShardCount(g))
		if !slices.Equal(names, []string{legacy}) {
			t.Fatalf("shard_count %d: tenants %v, want only the legacy tenant", shardCount, names)
		}
	}
	// A shared collection has no tenants to split, whatever its spaces record.
	shared := subtenantWireGeneration(8, true)
	shared.Collection = "SharedCollection"
	if got := generationShardCount(shared); got != 1 {
		t.Fatalf("shared collection: generationShardCount = %d, want 1", got)
	}
	ctx, err := versionContext(context.Background(), shared, subtenantWireOrg, subtenantWireCorpus, "v")
	if err != nil || tenantFrom(ctx) != "" {
		t.Fatalf("shared collection routed to tenant %q, %v", tenantFrom(ctx), err)
	}
}

func TestSubtenantWireGenerationShardCountIsLargestRecorded(t *testing.T) {
	g := subtenantWireGeneration(4, true)
	// Rollback can append a served space without an index; carry stamps
	// the generation's own count. Neither changes it.
	g.Spaces = append(g.Spaces, content.GenerationSpace{ID: "rollback", Role: content.SpaceServed},
		content.GenerationSpace{ID: "carried", Index: &content.VectorIndex{Quantization: content.QuantizationRQ8, ShardCount: 4}})
	if got := g.ShardCount(); got != 4 {
		t.Fatalf("ShardCount = %d, want 4", got)
	}
	g.Spaces[0].Index.ShardCount = 1000 // never written: Validate refuses it
	if got := g.ShardCount(); got != content.MaxShardCount {
		t.Fatalf("out-of-range ShardCount = %d, want clamp to %d", got, content.MaxShardCount)
	}
}

func TestSubtenantWireValidateRejectsOutOfRangeShardCount(t *testing.T) {
	for _, n := range []int{0, 1, 2, 8, content.MaxShardCount} {
		if err := (content.VectorIndex{Quantization: content.QuantizationRQ8, ShardCount: n}).Validate(); err != nil {
			t.Fatalf("shard_count %d rejected: %v", n, err)
		}
	}
	for _, n := range []int{-1, -64, content.MaxShardCount + 1, 1 << 20} {
		err := (content.VectorIndex{Quantization: content.QuantizationRQ8, ShardCount: n}).Validate()
		if err == nil || !strings.Contains(err.Error(), "shard_count") {
			t.Fatalf("shard_count %d accepted: %v", n, err)
		}
	}
}

// Generations and registry rows recorded before shard counts must encode,
// and so compare and hash, exactly as they did.
func TestSubtenantWireUnshardedIndexJSONUnchanged(t *testing.T) {
	for _, index := range []content.VectorIndex{
		content.DefaultVectorIndex,
		{Quantization: content.QuantizationRQ1, RescoreLimit: 512, MaxConnections: 16},
		{Quantization: content.QuantizationRQ8, ShardCount: 0},
	} {
		raw, err := json.Marshal(index)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "shard_count") {
			t.Fatalf("unsharded index encodes a shard count: %s", raw)
		}
		var back content.VectorIndex
		if err := json.Unmarshal(raw, &back); err != nil || back != index {
			t.Fatalf("round trip %s = %+v, %v", raw, back, err)
		}
	}
	raw, _ := json.Marshal(content.VectorIndex{Quantization: content.QuantizationRQ8, ShardCount: 8})
	if string(raw) != `{"quantization":"rq-8","shard_count":8}` {
		t.Fatalf("sharded index JSON = %s", raw)
	}
	g := subtenantWireGeneration(0, true)
	if a, b := (&Store{}).VectorName(g, subtenantWireSpace), (&Store{}).VectorName(subtenantWireGeneration(8, true), subtenantWireSpace); a != b {
		t.Fatalf("shard count changed the named vector: %s != %s", a, b)
	}
}

func TestSubtenantWirePartitionByShardIsDeterministic(t *testing.T) {
	versions := make([]string, 200)
	for i := range versions {
		versions[i] = fmt.Sprintf("v-%d", i)
	}
	for _, n := range []int{2, 4, 8, 64} {
		groups := partitionByShard(versions, n, func(v string) string { return v })
		again := partitionByShard(versions, n, func(v string) string { return v })
		if !reflect.DeepEqual(groups, again) {
			t.Fatalf("%d shards: partition differs between calls", n)
		}
		total := 0
		for shard, group := range groups {
			total += len(group)
			if !slices.IsSortedFunc(group, func(a, b string) int {
				return slices.Index(versions, a) - slices.Index(versions, b)
			}) {
				t.Fatalf("%d shards: shard %d lost input order", n, shard)
			}
			for _, v := range group {
				if versionShard(v, n) != shard || recordShardIndex(v, n) != shard {
					t.Fatalf("%d shards: %s placed in %d", n, v, shard)
				}
			}
		}
		if total != len(versions) {
			t.Fatalf("%d shards: partitioned %d of %d", n, total, len(versions))
		}
	}
}

// Sharding changes where objects live, never what they are: every write
// path leaves the same objects as an unsharded generation, each in its
// Version's sub-tenant and none in the legacy tenant.
func TestSubtenantWirePublishRoutesEveryObjectToItsVersionShard(t *testing.T) {
	ctx := context.Background()
	for _, item := range []bool{true, false} {
		for _, shardCount := range []int{4, 8} {
			t.Run(fmt.Sprintf("item=%t/shards=%d", item, shardCount), func(t *testing.T) {
				docs := subtenantWireDocuments(t, subtenantWireGeneration(0, item), 24)

				single := newFakeWeaviate()
				if err := subtenantWireStore(single).PublishDocuments(ctx, subtenantWireGeneration(0, item), subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
					t.Fatal(err)
				}
				sharded := newFakeWeaviate()
				g := subtenantWireGeneration(shardCount, item)
				if err := subtenantWireStore(sharded).PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
					t.Fatal(err)
				}
				// The per-document path (Publish, then PublishEmbeddings)
				// must land in the same tenants.
				each := newFakeWeaviate()
				for _, d := range docs {
					if err := subtenantWireStore(each).Publish(ctx, g, subtenantWireOrg, subtenantWireCorpus, d.Namespace, d.Version, d.Segmentation); err != nil {
						t.Fatal(err)
					}
					if err := subtenantWireStore(each).PublishEmbeddings(ctx, g, subtenantWireOrg, d.Embeddings); err != nil {
						t.Fatal(err)
					}
				}

				want, wantTenants := subtenantWireByUUID(t, single)
				got, tenants := subtenantWireByUUID(t, sharded)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("sharded objects differ from unsharded publication (%d vs %d)", len(got), len(want))
				}
				legacy := tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)
				for id, tenant := range wantTenants {
					if tenant != legacy {
						t.Fatalf("unsharded object %s in tenant %s", id, tenant)
					}
				}
				used := map[string]bool{}
				sharded.mu.Lock()
				for _, object := range sharded.objects {
					version := object.props["versionId"].GetTextValue()
					if want := subtenantWireTenantOf(shardCount, version); object.message.GetTenant() != want {
						sharded.mu.Unlock()
						t.Fatalf("object of %s in %s, want %s", version, object.message.GetTenant(), want)
					}
					used[object.message.GetTenant()] = true
				}
				sharded.mu.Unlock()
				if used[legacy] {
					t.Fatal("a sharded generation wrote to its legacy tenant")
				}
				if len(used) < 2 {
					t.Fatalf("24 Versions used %d of %d sub-tenants", len(used), shardCount)
				}
				eachObjects, eachTenants := subtenantWireByUUID(t, each)
				if !reflect.DeepEqual(eachTenants, tenants) || len(eachObjects) != len(got) {
					t.Fatal("per-document publication placed objects in other tenants than the batch")
				}
			})
		}
	}
}

// subtenantWireSchema remembers the class a store writes, so named-vector
// reconciliation reads back what it wrote, as Weaviate does.
type subtenantWireSchema struct {
	mu      sync.Mutex
	classes map[string][]byte
}

// serve answers a class read or write and reports whether it did.
func (m *subtenantWireSchema) serve(r *http.Request) (int, []byte, bool) {
	class, ok := strings.CutPrefix(r.URL.Path, "/v1/schema/")
	if !ok || class == "" || strings.Contains(class, "/") {
		return 0, nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.classes == nil {
		m.classes = map[string][]byte{}
	}
	switch r.Method {
	case http.MethodGet:
		if raw, ok := m.classes[class]; ok {
			return http.StatusOK, raw, true
		}
		return http.StatusOK, []byte(`{"class":"` + class + `","properties":[],"vectorConfig":{}}`), true
	case http.MethodPut:
		raw, _ := io.ReadAll(r.Body)
		m.classes[class] = raw
		return http.StatusOK, raw, true
	}
	return 0, nil, false
}

// subtenantWireTenantRecorder records the tenant of every REST request the
// store sends before the fake answers it.
type subtenantWireTenantRecorder struct {
	next    http.RoundTripper
	schema  subtenantWireSchema
	mu      sync.Mutex
	tenants map[string][]string // method -> tenants, in order
}

func (r *subtenantWireTenantRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if code, body, ok := r.schema.serve(req); ok {
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: req}, nil
	}
	r.mu.Lock()
	if r.tenants == nil {
		r.tenants = map[string][]string{}
	}
	r.tenants[req.Method] = append(r.tenants[req.Method], req.URL.Query().Get("tenant"))
	r.mu.Unlock()
	return r.next.RoundTrip(req)
}

func (r *subtenantWireTenantRecorder) of(method string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.tenants[method])
}

// subtenantWireStore is a store over f that remembers its schema writes.
func subtenantWireStore(f *fakeWeaviate) *Store {
	s, _ := subtenantWireRecordingStore(f)
	return s
}

func subtenantWireRecordingStore(f *fakeWeaviate) (*Store, *subtenantWireTenantRecorder) {
	recorder := &subtenantWireTenantRecorder{next: f}
	s := newStore("http://weaviate.invalid", recorder, nil)
	s.grpc = f
	return s, recorder
}

// Lexical updates name segments only: each patch goes to the sub-tenant
// holding the segment, and a segment no sub-tenant holds is missing.
func TestSubtenantWireLexicalUpdatePatchesInTheOwningShard(t *testing.T) {
	ctx := context.Background()
	const shardCount = 4
	g := subtenantWireGeneration(shardCount, true)
	f := newFakeWeaviate()
	docs := subtenantWireDocuments(t, g, 12)
	if err := subtenantWireStore(f).PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
		t.Fatal(err)
	}
	s, recorder := subtenantWireRecordingStore(f)
	var updates []content.SegmentLexicalUpdate
	want := map[string]bool{}
	for _, d := range docs {
		updates = append(updates, content.SegmentLexicalUpdate{SegmentID: d.Segmentation.Segments[0].ID, LexicalText: "keywords " + d.Version.ID})
		want[subtenantWireTenantOf(shardCount, d.Version.ID)] = true
	}
	if err := s.UpdateLexicalText(ctx, g, subtenantWireOrg, subtenantWireCorpus, updates); err != nil {
		t.Fatal(err)
	}
	patched := recorder.of(http.MethodPatch)
	if len(patched) == 0 {
		t.Fatal("no lexical patch was sent")
	}
	for _, tenant := range patched {
		if !want[tenant] {
			t.Fatalf("patched tenant %q holds none of the updated segments", tenant)
		}
	}
	missing := []content.SegmentLexicalUpdate{{SegmentID: "wire-segment-absent", LexicalText: "keywords"}}
	if err := s.UpdateLexicalText(ctx, g, subtenantWireOrg, subtenantWireCorpus, missing); !errors.Is(err, retrieval.ErrProjectionMissing) {
		t.Fatalf("segment absent from every sub-tenant: %v, want ErrProjectionMissing", err)
	}
}

// subtenantWirePurgeFake counts gRPC batch deletes per tenant.
type subtenantWirePurgeFake struct {
	*fakeWeaviate
	mu      sync.Mutex
	tenants []string
}

func (f *subtenantWirePurgeFake) BatchDelete(ctx context.Context, req *pb.BatchDeleteRequest, opts ...grpc.CallOption) (*pb.BatchDeleteReply, error) {
	f.mu.Lock()
	f.tenants = append(f.tenants, req.GetTenant())
	f.mu.Unlock()
	return f.fakeWeaviate.BatchDelete(ctx, req, opts...)
}

func TestSubtenantWireVersionPurgeDeletesOnlyInTheVersionShard(t *testing.T) {
	ctx := context.Background()
	const shardCount = 8
	g := subtenantWireGeneration(shardCount, true)
	inner := newFakeWeaviate()
	docs := subtenantWireDocuments(t, g, 10)
	if err := subtenantWireStore(inner).PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
		t.Fatal(err)
	}
	before := len(inner.snapshot(t))
	fake := &subtenantWirePurgeFake{fakeWeaviate: inner}
	s := subtenantWireStore(inner)
	s.grpc = fake
	var lookups atomic.Int32
	s.GenerationShards = func(_ context.Context, id string) (int, error) {
		lookups.Add(1)
		if id != subtenantWireGen {
			t.Errorf("resolved generation %q", id)
		}
		return shardCount, nil
	}
	victim := docs[3].Version.ID
	result, err := s.PurgeVersionInGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, victim, false)
	if err != nil || !result.Complete {
		t.Fatalf("purge: %+v, %v", result, err)
	}
	if want := []string{subtenantWireTenantOf(shardCount, victim)}; !slices.Equal(fake.tenants, want) {
		t.Fatalf("purge deleted in %v, want only %v", fake.tenants, want)
	}
	after := inner.snapshot(t)
	if removed := before - len(after); removed != 3 { // item anchor and two passages
		t.Fatalf("purge removed %d objects, want 3", removed)
	}
	inner.mu.Lock()
	for _, object := range inner.objects {
		if object.props["versionId"].GetTextValue() == victim {
			t.Errorf("object of the purged Version survived in %s", object.message.GetTenant())
		}
	}
	inner.mu.Unlock()
	// The count is fixed for a generation's life: one lookup serves it.
	if _, err := s.PurgeVersionInGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, docs[4].Version.ID, false); err != nil {
		t.Fatal(err)
	}
	if n := lookups.Load(); n != 1 {
		t.Fatalf("shard count resolved %d times, want 1", n)
	}
}

// subtenantWireTenantAdmin answers the tenant schema API and records every
// tenant list it receives.
type subtenantWireTenantAdmin struct {
	mu       sync.Mutex
	requests []string // "METHOD name,name,..."
	status   int
}

func (a *subtenantWireTenantAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var names []string
	var specs []tenantSpec
	if json.Unmarshal(raw, &specs) == nil && len(specs) > 0 && specs[0].Name != "" {
		for _, spec := range specs {
			names = append(names, spec.Name+"="+spec.ActivityStatus)
		}
	} else {
		_ = json.Unmarshal(raw, &names)
	}
	a.mu.Lock()
	a.requests = append(a.requests, r.Method+" "+r.URL.Path+" "+strings.Join(names, ","))
	status := a.status
	a.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	_, _ = w.Write([]byte("[]"))
}

func subtenantWireTenantRequests(method, state string, names []string) string {
	listed := slices.Clone(names)
	if state != "" {
		for i := range listed {
			listed[i] += "=" + state
		}
	}
	return method + " " + tenantsPath(InitialCollection) + " " + strings.Join(listed, ",")
}

func TestSubtenantWireLifecycleCoversEverySubTenant(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		resolver func(context.Context, string) (int, error)
		names    []string
	}{
		{"nil resolver", nil, []string{tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)}},
		{"zero", func(context.Context, string) (int, error) { return 0, nil }, []string{tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)}},
		{"one", func(context.Context, string) (int, error) { return 1, nil }, []string{tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)}},
		{"four", func(context.Context, string) (int, error) { return 4, nil }, allShardTenantNames(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, 4)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admin := &subtenantWireTenantAdmin{}
			server := httptest.NewServer(admin)
			defer server.Close()
			s := New(server.URL)
			s.GenerationShards = tc.resolver
			if err := s.EnsureGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen); err != nil {
				t.Fatal(err)
			}
			if err := s.SetGenerationActive(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, false); err != nil {
				t.Fatal(err)
			}
			if _, err := s.PurgeGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen); err != nil {
				t.Fatal(err)
			}
			want := []string{
				subtenantWireTenantRequests(http.MethodPost, "ACTIVE", tc.names),
				subtenantWireTenantRequests(http.MethodPut, "INACTIVE", tc.names),
				subtenantWireTenantRequests(http.MethodDelete, "", tc.names),
			}
			if !slices.Equal(admin.requests, want) {
				t.Fatalf("tenant requests\n got %q\nwant %q", admin.requests, want)
			}
			// Shared collections have no tenants and never resolve.
			if err := s.EnsureGeneration(ctx, "SharedCollection", subtenantWireOrg, subtenantWireCorpus, subtenantWireGen); err != nil || len(admin.requests) != 3 {
				t.Fatalf("shared collection provisioning: %v, %d requests", err, len(admin.requests))
			}
		})
	}
}

func TestSubtenantWireLifecycleFailsClosedOnResolverErrors(t *testing.T) {
	ctx := context.Background()
	admin := &subtenantWireTenantAdmin{}
	server := httptest.NewServer(admin)
	defer server.Close()
	boom := errors.New("generation store unavailable")
	for _, tc := range []struct {
		resolver func(context.Context, string) (int, error)
		want     string
	}{
		{func(context.Context, string) (int, error) { return 0, boom }, boom.Error()},
		{func(context.Context, string) (int, error) { return -1, nil }, "outside"},
		{func(context.Context, string) (int, error) { return content.MaxShardCount + 1, nil }, "outside"},
	} {
		s := New(server.URL)
		s.GenerationShards = tc.resolver
		errs := []error{
			s.EnsureGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen),
			s.SetGenerationActive(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, true),
		}
		_, err := s.PurgeGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)
		errs = append(errs, err)
		_, err = s.PurgeVersionInGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, "v", false)
		errs = append(errs, err)
		for i, err := range errs {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("call %d: %v, want error containing %q", i, err, tc.want)
			}
		}
	}
	if len(admin.requests) != 0 {
		t.Fatalf("an unresolved generation reached Weaviate: %q", admin.requests)
	}
}

// subtenantWireEngine is a deterministic ranking engine behind the GraphQL
// API: each tenant holds rows with fixed scores and answers a query with its
// top `limit` rows by score, then segment id. Tenants answer in parallel.
type subtenantWireEngine struct {
	rows   map[string][]subtenantWireRow // tenant -> rows
	schema subtenantWireSchema

	mu       sync.Mutex
	queried  []string
	started  chan string
	block    chan struct{} // when set, queries wait for it or their cancellation
	finished chan struct{}
	fail     string // tenant answering HTTP 500
	// nativeHybrid counts Weaviate hybrid queries, which fuse per tenant.
	nativeHybrid int
}

type subtenantWireRow struct {
	segment, version string
	score            float64
	dense            float64 // vector score when set; score otherwise
}

func (r subtenantWireRow) rank(semantic bool) float64 {
	if semantic && r.dense != 0 {
		return r.dense
	}
	return r.score
}

var (
	subtenantWireTenantArg = regexp.MustCompile(`tenant:"([0-9a-f]{64})"`)
	subtenantWireLimitArg  = regexp.MustCompile(`limit:(\d+)\)`)
)

func (e *subtenantWireEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if code, body, ok := e.schema.serve(r); ok {
		w.WriteHeader(code)
		_, _ = w.Write(body)
		return
	}
	if r.URL.Path != "/v1/graphql" {
		_, _ = w.Write([]byte(`{}`))
		return
	}
	var body struct{ Query string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tenant := ""
	if m := subtenantWireTenantArg.FindStringSubmatch(body.Query); m != nil {
		tenant = m[1]
	}
	limit := 0
	if m := subtenantWireLimitArg.FindStringSubmatch(body.Query); m != nil {
		limit, _ = strconv.Atoi(m[1])
	}
	e.mu.Lock()
	e.queried = append(e.queried, tenant)
	if strings.Contains(body.Query, "hybrid:") {
		e.nativeHybrid++
	}
	e.mu.Unlock()
	if e.started != nil {
		e.started <- tenant
	}
	if e.block != nil {
		select {
		case <-e.block:
		case <-r.Context().Done():
			e.finished <- struct{}{}
			return
		}
	}
	if tenant == e.fail {
		http.Error(w, "shard unavailable", http.StatusInternalServerError)
		return
	}
	rows := slices.Clone(e.rows[tenant])
	semantic := strings.Contains(body.Query, "nearVector")
	slices.SortStableFunc(rows, func(a, b subtenantWireRow) int {
		if sa, sb := a.rank(semantic), b.rank(semantic); sa != sb {
			if sa > sb {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.segment, b.segment); c != 0 {
			return c
		}
		return strings.Compare(a.version, b.version)
	})
	rows = rows[:min(len(rows), limit)]
	out := make([]map[string]any, len(rows))
	for i, row := range rows {
		additional := map[string]any{"score": strconv.FormatFloat(row.score, 'g', -1, 64), "distance": nil}
		if semantic {
			additional = map[string]any{"score": nil, "distance": 1 - row.rank(true)}
		}
		out[i] = map[string]any{"segmentId": row.segment, "generationId": subtenantWireGen, "versionId": row.version, "_additional": additional}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"Get": map[string]any{InitialCollection: out}}})
}

func (e *subtenantWireEngine) queriedTenants() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.queried)
}

// subtenantWireCorpusRows is one generation's rows with many score ties,
// placed for shardCount sub-tenants as publication places them.
func subtenantWireCorpusRows(shardCount int) map[string][]subtenantWireRow {
	scores := []float64{0.91, 0.75, 0.75, 0.75, 0.5, 0.5, 0.33, 0.33, 0.33, 0.33, 0.1, 0.02}
	out := map[string][]subtenantWireRow{}
	for i := range 72 {
		version := fmt.Sprintf("rank-version-%02d", i)
		row := subtenantWireRow{
			// Segment ids deliberately disagree with Version order.
			segment: fmt.Sprintf("rank-segment-%02d", (i*37)%72),
			version: version,
			score:   scores[i%len(scores)],
		}
		tenant := subtenantWireTenantOf(shardCount, version)
		out[tenant] = append(out[tenant], row)
	}
	// A skewed hot set: the 40 best rows all live in one sub-tenant (shard 0
	// of 2, 4 and 8), so a per-sub-tenant shortlist shorter than K would
	// lose part of the true top K.
	for i, hot := 0, 0; hot < 40; i++ {
		version := fmt.Sprintf("hot-version-%03d", i)
		if versionShard(version, 8) != 0 {
			continue
		}
		row := subtenantWireRow{segment: fmt.Sprintf("hot-segment-%02d", (hot*7)%40), version: version, score: 0.99}
		if hot%5 == 0 {
			row.score = 0.995
		}
		tenant := subtenantWireTenantOf(shardCount, version)
		out[tenant] = append(out[tenant], row)
		hot++
	}
	return out
}

func subtenantWireSearch(t testing.TB, shardCount int, q retrieval.Request) ([]content.Candidate, *subtenantWireEngine) {
	t.Helper()
	engine := &subtenantWireEngine{rows: subtenantWireCorpusRows(shardCount)}
	server := httptest.NewServer(engine)
	t.Cleanup(server.Close)
	got, err := New(server.URL).Search(context.Background(), []retrieval.Route{subtenantWireRoute(subtenantWireGeneration(shardCount, false))}, subtenantWireScope(), q)
	if err != nil {
		t.Fatalf("%d shards: %v", shardCount, err)
	}
	return got, engine
}

// A sharded generation ranks exactly as one tenant holding the same rows:
// the same candidates in the same order, ties included, for every K.
func TestSubtenantWireSearchMatchesSingleTenantRanking(t *testing.T) {
	for _, mode := range []string{"lexical", "semantic"} {
		for _, k := range []int{0, 1, 3, 4, 5, 17, 40, 50, 72, 112, 150} {
			q := retrieval.Request{Query: "beacon", Mode: mode, K: k}
			if mode == "semantic" {
				q.Vector = []float32{1, 0, 0}
			}
			want, _ := subtenantWireSearch(t, 0, q)
			if len(want) != min(cmp.Or(k, retrieval.CandidateLimit), 112) {
				t.Fatalf("%s K=%d: single tenant returned %d", mode, k, len(want))
			}
			if again, _ := subtenantWireSearch(t, 1, q); !reflect.DeepEqual(again, want) {
				t.Fatalf("%s K=%d: shard_count 1 ranks differently from 0", mode, k)
			}
			for _, shardCount := range []int{2, 4, 8} {
				got, _ := subtenantWireSearch(t, shardCount, q)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s K=%d shards=%d:\n got %v\nwant %v", mode, k, shardCount, got, want)
				}
			}
		}
	}
}

func TestSubtenantWireSearchQueriesEachTenantOnce(t *testing.T) {
	q := retrieval.Request{Query: "beacon", Mode: "lexical", K: 10}
	_, engine := subtenantWireSearch(t, 0, q)
	legacy := tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)
	if got := engine.queriedTenants(); !slices.Equal(got, []string{legacy}) {
		t.Fatalf("unsharded search queried %v, want one query of the legacy tenant", got)
	}
	_, engine = subtenantWireSearch(t, 8, q)
	got := engine.queriedTenants()
	slices.Sort(got)
	want := allShardTenantNames(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, 8)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("sharded search queried %d tenants %v, want each of the 8 sub-tenants once", len(got), got)
	}
}

// The unsharded route resolves its tenant and ranks without any goroutine
// or merge buffer; the shard count costs it no allocation.
func TestSubtenantWireUnshardedRoutingAllocatesNothing(t *testing.T) {
	g := subtenantWireGeneration(0, true)
	ctx := context.Background()
	tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen) // warm the name cache
	allocs := testing.AllocsPerRun(100, func() {
		if generationShardCount(g) != 1 {
			panic("sharded")
		}
	})
	if allocs != 0 {
		t.Fatalf("generationShardCount allocated %.1f times", allocs)
	}
	base := testing.AllocsPerRun(100, func() {
		_, _ = tenantContext(ctx, g.Collection, subtenantWireOrg, subtenantWireCorpus, g.ID)
	})
	routed := testing.AllocsPerRun(100, func() {
		_, _ = versionContext(ctx, g, subtenantWireOrg, subtenantWireCorpus, "v")
	})
	if routed != base {
		t.Fatalf("versionContext allocates %.1f, tenantContext %.1f", routed, base)
	}
}

// All sub-tenants are queried in parallel; cancelling the search cancels
// every one of them and returns the cancellation, not partial results.
func TestSubtenantWireSearchFansOutInParallelAndCancels(t *testing.T) {
	const shardCount = 8
	engine := &subtenantWireEngine{
		rows:     subtenantWireCorpusRows(shardCount),
		started:  make(chan string, shardCount),
		block:    make(chan struct{}),
		finished: make(chan struct{}, shardCount),
	}
	server := httptest.NewServer(engine)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := New(server.URL).Search(ctx, []retrieval.Route{subtenantWireRoute(subtenantWireGeneration(shardCount, false))}, subtenantWireScope(), retrieval.Request{Query: "beacon", Mode: "lexical", K: 5})
		done <- err
	}()
	// Every sub-tenant query is in flight at once: none can finish before
	// the search is cancelled.
	for range shardCount {
		<-engine.started
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sharded search: %v", err)
	}
	for range shardCount {
		<-engine.finished
	}
	if n := len(engine.queriedTenants()); n != shardCount {
		t.Fatalf("queried %d sub-tenants, want %d", n, shardCount)
	}
}

func TestSubtenantWireSearchFailsWhenAnyShardFails(t *testing.T) {
	const shardCount = 4
	engine := &subtenantWireEngine{rows: subtenantWireCorpusRows(shardCount), fail: subtenantWireTenantOf(shardCount, "rank-version-05")}
	server := httptest.NewServer(engine)
	defer server.Close()
	got, err := New(server.URL).Search(context.Background(), []retrieval.Route{subtenantWireRoute(subtenantWireGeneration(shardCount, false))}, subtenantWireScope(), retrieval.Request{Query: "beacon", Mode: "lexical", K: 5})
	if err == nil || got != nil {
		t.Fatalf("one failed sub-tenant returned %d candidates, %v; want an error and no partial ranking", len(got), err)
	}
}

func TestSubtenantWireRowMergeOrdersLikeOneTenant(t *testing.T) {
	row := func(segment string, score float64) itemRow {
		return itemRow{SegmentID: segment, GenerationID: subtenantWireGen, scoreVal: score, hasScore: true}
	}
	dist := func(segment string, distance float64) itemRow {
		return itemRow{SegmentID: segment, GenerationID: subtenantWireGen, distanceVal: distance, hasDistance: true}
	}
	ids := func(rows []itemRow) []string {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.SegmentID
		}
		return out
	}
	lexical := [][]itemRow{{row("b", 0.9), row("d", 0.5), row("z", 0.5)}, nil, {row("a", 0.9), row("c", 0.5), row("e", 0.1)}}
	if got := ids(mergeShardRows(lexical, searchBranch{mode: "lexical"}, searchOrder{}, 5)); !slices.Equal(got, []string{"a", "b", "c", "d", "z"}) {
		t.Fatalf("BM25 merge %v", got)
	}
	semantic := [][]itemRow{{dist("b", 0.1), dist("c", 0.4)}, {dist("a", 0.1), dist("d", 0.2)}}
	if got := ids(mergeShardRows(semantic, searchBranch{mode: "semantic"}, searchOrder{}, 3)); !slices.Equal(got, []string{"a", "b", "d"}) {
		t.Fatalf("distance merge %v", got)
	}
	ordered := [][]itemRow{{row("b", 0), row("x", 0)}, {row("a", 0), row("c", 0)}}
	if got := ids(mergeShardRows(ordered, searchBranch{}, passageOrder, 0)); !slices.Equal(got, []string{"a", "b", "c", "x"}) {
		t.Fatalf("segment order merge %v", got)
	}
	if got := ids(mergeShardRows(ordered, searchBranch{}, searchOrder{field: "segmentId", desc: true}, 2)); !slices.Equal(got, []string{"x", "c"}) {
		t.Fatalf("descending merge %v", got)
	}
	// Unranked, unordered reads keep shard order: Weaviate does not order them.
	if got := ids(mergeShardRows(ordered, searchBranch{}, searchOrder{}, 3)); !slices.Equal(got, []string{"b", "x", "a"}) {
		t.Fatalf("unordered merge %v", got)
	}
}

func TestSubtenantWireFanoutPrunesVersionPinnedReads(t *testing.T) {
	fan := &shardFanout{org: subtenantWireOrg, corpusID: subtenantWireCorpus, generationID: subtenantWireGen, count: 8}
	if got := fan.shards(filter{}); len(got) != 8 {
		t.Fatalf("unpinned read reaches %v", got)
	}
	v1, v2 := "pin-a", "pin-b"
	want := []int{versionShard(v1, 8), versionShard(v2, 8)}
	slices.Sort(want)
	want = slices.Compact(want)
	pinned := and(equal(itemKind, "passage"), and(containsAny("versionId", []string{v2, v1}), equal("segmentId", "s")))
	if got := fan.shards(pinned); !slices.Equal(got, want) {
		t.Fatalf("pinned read reaches %v, want %v", got, want)
	}
	if got := fan.shards(equal("versionId", v1)); !slices.Equal(got, []int{versionShard(v1, 8)}) {
		t.Fatalf("equal pin reaches %v", got)
	}
	// A pin under OR does not bound the rows.
	if got := fan.shards(or(equal("versionId", v1), equal("segmentId", "s"))); len(got) != 8 {
		t.Fatalf("OR pin reaches %v, want every sub-tenant", got)
	}
	if got := fan.shards(containsAny("versionId", nil)); len(got) != 0 {
		t.Fatalf("empty pin reaches %v", got)
	}
}

// Many sharded routes share one budget of sub-tenant queries.
func TestSubtenantWireRoutesShareTheShardBudget(t *testing.T) {
	ctx := context.WithValue(context.Background(), shardSlotsKey{}, semaphore.NewWeighted(2))
	first, err := acquireShardSlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := acquireShardSlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := acquireShardSlot(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("exhausted budget: %v, want the caller's cancellation", err)
	}
	first()
	third, err := acquireShardSlot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second()
	third()
	release, err := acquireShardSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	release() // no budget: a no-op
}

// Item generations rank, group and attach display payloads per sub-tenant:
// the sharded result, display included, is the unsharded one.
func TestSubtenantWireItemSearchMatchesSingleTenantWithDisplay(t *testing.T) {
	ctx := context.Background()
	docs := subtenantWireDocuments(t, subtenantWireGeneration(0, true), 9)
	search := func(shardCount int) []content.Candidate {
		f := newFakeWeaviate()
		g := subtenantWireGeneration(shardCount, true)
		if err := subtenantWireStore(f).PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
			t.Fatal(err)
		}
		got, err := subtenantWireStore(f).Search(ctx, []retrieval.Route{subtenantWireRoute(g)}, subtenantWireScope(), retrieval.Request{Query: "beacon", Mode: "lexical", K: 50, IncludeLead: true})
		if err != nil {
			t.Fatalf("%d shards: %v", shardCount, err)
		}
		return got
	}
	want := search(0)
	if len(want) != 2*len(docs) {
		t.Fatalf("unsharded item search found %d of %d passages", len(want), 2*len(docs))
	}
	if !slices.ContainsFunc(want, func(c content.Candidate) bool { return c.DisplayPayload != nil }) {
		t.Fatal("unsharded item search attached no display payload; the comparison would not cover display")
	}
	for _, shardCount := range []int{4, 8} {
		if got := search(shardCount); !reflect.DeepEqual(got, want) {
			t.Fatalf("%d shards:\n got %+v\nwant %+v", shardCount, got, want)
		}
	}
}

// Provisioning can read a generation its caller has not committed, so it
// asks every time; lifecycle calls on a committed generation ask once.
func TestSubtenantWireProvisioningResolvesFresh(t *testing.T) {
	ctx := context.Background()
	admin := &subtenantWireTenantAdmin{}
	server := httptest.NewServer(admin)
	defer server.Close()
	s := New(server.URL)
	counts := []int{8, 4, 4, 4}
	var calls atomic.Int32
	s.GenerationShards = func(context.Context, string) (int, error) {
		return counts[calls.Add(1)-1], nil
	}
	for range 2 {
		if err := s.EnsureGeneration(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.SetGenerationActive(ctx, InitialCollection, subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, true); err != nil {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("resolver called %d times, want 2 provisioning reads and 1 remembered lifecycle read", n)
	}
	want := []string{
		subtenantWireTenantRequests(http.MethodPost, "ACTIVE", allShardTenantNames(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, 8)),
		subtenantWireTenantRequests(http.MethodPost, "ACTIVE", allShardTenantNames(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, 4)),
		subtenantWireTenantRequests(http.MethodPut, "ACTIVE", allShardTenantNames(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, 4)),
		subtenantWireTenantRequests(http.MethodPut, "ACTIVE", allShardTenantNames(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, 4)),
	}
	if !slices.Equal(admin.requests, want) {
		t.Fatalf("tenant requests\n got %q\nwant %q", admin.requests, want)
	}
}

// subtenantWireRanker is a gRPC Weaviate that ranks: BM25 scores item
// anchors by Version and passages by segment from fixed tables, nearVector
// scores the passages storing its target vector by segment, a text sort orders by the text, and a group
// request is answered as a server without grouping answers it. Everything
// else is fakeWeaviate. Ties order by segment id.
type subtenantWireRanker struct {
	*fakeWeaviate
	bm25  map[string]float64 // item anchors by Version, passages by segment
	dense map[string]float64 // passages by segment
}

func (f *subtenantWireRanker) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	base := proto.Clone(req).(*pb.SearchRequest)
	base.Bm25Search, base.NearVector, base.HybridSearch, base.GroupBy, base.SortBy = nil, nil, nil, nil, nil
	base.Limit = 1 << 20
	reply, err := f.fakeWeaviate.Search(ctx, base, opts...)
	if err != nil {
		return nil, err
	}
	if req.GetHybridSearch() != nil {
		return nil, errors.New("ranker: native hybrid reached the server")
	}
	type hit struct {
		result  *pb.SearchResult
		segment string
		version string
		score   float64
		sortKey string
	}
	var hits []hit
	f.mu.Lock()
	for _, r := range reply.GetResults() {
		object := f.objects[fakeKey(req.GetTenant(), r.GetMetadata().GetId())]
		h := hit{result: r, segment: object.props["segmentId"].GetTextValue(), version: object.props["versionId"].GetTextValue()}
		switch {
		case req.GetBm25Search() != nil:
			key := h.segment
			if object.props[itemKind].GetTextValue() == "item" {
				key = object.props["versionId"].GetTextValue()
			}
			score, ok := f.bm25[key]
			if !ok {
				continue // no matching term
			}
			h.score = score
			r.Metadata.Score, r.Metadata.ScorePresent = float32(score), true
		case req.GetNearVector() != nil:
			score, ok := f.dense[h.segment]
			if !ok || !slices.ContainsFunc(object.message.GetVectors(), func(v *pb.Vectors) bool {
				return slices.Contains(req.GetNearVector().GetTargets().GetTargetVectors(), v.GetName())
			}) {
				continue // item anchors and other graphs carry no such vector
			}
			h.score = score
			r.Metadata.Distance, r.Metadata.DistancePresent = float32(1-score), true
		}
		if sorts := req.GetSortBy(); len(sorts) > 0 {
			h.sortKey = object.props[sorts[0].GetPath()[0]].GetTextValue()
		}
		hits = append(hits, h)
	}
	f.mu.Unlock()
	ranked := req.GetBm25Search() != nil || req.GetNearVector() != nil
	slices.SortStableFunc(hits, func(a, b hit) int {
		if ranked && a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		if sorts := req.GetSortBy(); len(sorts) > 0 {
			if c := strings.Compare(a.sortKey, b.sortKey); c != 0 {
				if !sorts[0].GetAscending() {
					return -c
				}
				return c
			}
		}
		if ranked {
			if c := strings.Compare(a.segment, b.segment); c != 0 {
				return c
			}
			return strings.Compare(a.version, b.version)
		}
		return 0
	})
	hits = hits[:min(len(hits), int(req.GetLimit()))]
	out := &pb.SearchReply{}
	for _, h := range hits {
		out.Results = append(out.Results, h.result)
	}
	if req.GetGroupBy() != nil && len(out.Results) > 0 {
		// A server without grouping returns plain results; the store
		// reads the raw window instead.
		return out, nil
	}
	return out, nil
}

// subtenantWireHybridCorpus publishes n documents and scores them: the first
// `hot` Versions are true hits placed in sub-tenant 0 of 8 (so of 2 and 4
// too), strong in both legs, and the rest weak noise spread over the other
// sub-tenants. Each document has two passages scored apart, to exercise
// passage choice and grouping.
func subtenantWireHybridCorpus(t testing.TB, g content.Generation, hot, noise int) (*subtenantWireRanker, []retrieval.DocumentProjection) {
	t.Helper()
	var versions []string
	for i, h := 0, 0; h < hot; i++ {
		v := fmt.Sprintf("hybrid-hot-%03d", i)
		if versionShard(v, 8) == 0 {
			versions = append(versions, v)
			h++
		}
	}
	for i, n := 0, 0; n < noise; i++ {
		v := fmt.Sprintf("hybrid-noise-%03d", i)
		if versionShard(v, 8) != 0 {
			versions = append(versions, v)
			n++
		}
	}
	docs := make([]retrieval.DocumentProjection, len(versions))
	ranker := &subtenantWireRanker{fakeWeaviate: newFakeWeaviate(), bm25: map[string]float64{}, dense: map[string]float64{}}
	for i, version := range versions {
		v := content.Version{ID: version, RecordID: "record-" + version}
		seg := content.Segmentation{ID: "segmentation-" + version, VersionID: v.ID, Recipe: "fixed"}
		d := retrieval.DocumentProjection{Namespace: "namespace", Version: v}
		strong := i < hot
		item := 0.05 + 0.01*float64(i%7)
		if strong {
			item = 9 - 0.7*float64(i) // distinct, descending
		}
		ranker.bm25[version] = item
		for j := range 2 {
			id := fmt.Sprintf("%s-passage-%d", version, j)
			seg.Segments = append(seg.Segments, content.Segment{ID: id, Text: fmt.Sprintf("beacon passage %d of %s", j, version), Title: "Title"})
			score := 0.2 + 0.02*float64((i*3+j)%9)
			if strong {
				// Dense disagrees with BM25 order, so fusion decides.
				score = 0.95 - 0.04*float64((i*5+j*3)%hot)
			}
			ranker.dense[id] = score
			ranker.bm25[id] = item
			vector := []float32{float32(i + 1), float32(j + 1), 1}
			raw, err := content.VectorBytes(vector)
			if err != nil {
				t.Fatal(err)
			}
			d.Embeddings = append(d.Embeddings, content.EmbeddingData{Vector: vector, Artifact: content.Embedding{
				Organization: subtenantWireOrg, CorpusID: subtenantWireCorpus, VersionID: v.ID, SpaceID: subtenantWireSpace,
				SegmentID: id, Payload: content.Blob{SHA256: content.Hash(raw)},
			}})
		}
		d.Segmentation = seg
		docs[i] = d
	}
	return ranker, docs
}

func subtenantWireHybridSearch(t testing.TB, shardCount int, q retrieval.Request) []content.Candidate {
	t.Helper()
	ctx := context.Background()
	g := subtenantWireGeneration(shardCount, true)
	ranker, docs := subtenantWireHybridCorpus(t, g, 6, 35)
	s, _ := subtenantWireRecordingStore(ranker.fakeWeaviate)
	if err := s.PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
		t.Fatal(err)
	}
	s.grpc = ranker
	got, err := s.Search(ctx, []retrieval.Route{subtenantWireRoute(g)}, subtenantWireScope(), q)
	if err != nil {
		t.Fatalf("%d shards: %v", shardCount, err)
	}
	return got
}

// Hybrid fusion normalizes each leg over its window. Sharded generations
// fuse once over windows merged from every sub-tenant, so sub-tenants that
// hold only weak noise cannot rescale it to the top: the answer is the
// single-tenant answer, scores, passages, grouping and display included.
func TestSubtenantWireHybridMatchesSingleTenantUnderSkew(t *testing.T) {
	for _, fusion := range []string{retrieval.FusionRelativeScore, retrieval.FusionRanked} {
		for _, groupBy := range []string{"", "record"} {
			for _, k := range []int{3, 4, 6, 10} {
				for _, alpha := range []float64{0.25, 0.5, 0.8} {
					name := fmt.Sprintf("%s/group=%q/K=%d/alpha=%g", fusion, groupBy, k, alpha)
					q := retrieval.Request{Query: "beacon", Mode: "hybrid", K: k, GroupBy: groupBy, Vector: []float32{1, 0, 0},
						Hybrid: &retrieval.HybridOptions{Alpha: alpha, Fusion: fusion}}
					want := subtenantWireHybridSearch(t, 0, q)
					if len(want) != k {
						t.Fatalf("%s: single tenant returned %d", name, len(want))
					}
					for _, c := range want[:min(k, 6)] {
						if !strings.HasPrefix(c.VersionID, "hybrid-hot-") {
							t.Fatalf("%s: single tenant ranks noise %s in its top %d", name, c.VersionID, min(k, 6))
						}
					}
					for _, shardCount := range []int{4, 8} {
						if got := subtenantWireHybridSearch(t, shardCount, q); !reflect.DeepEqual(got, want) {
							t.Fatalf("%s shards=%d:\n got %v\nwant %v", name, shardCount, subtenantWireBrief(got), subtenantWireBrief(want))
						}
					}
				}
			}
		}
	}
}

// Every lexical and semantic item search, grouped or not, matches too.
func TestSubtenantWireItemLegsMatchSingleTenant(t *testing.T) {
	for _, mode := range []string{"lexical", "semantic"} {
		for _, groupBy := range []string{"", "record"} {
			for _, k := range []int{1, 5, 12} {
				q := retrieval.Request{Query: "beacon", Mode: mode, K: k, GroupBy: groupBy, Vector: []float32{1, 0, 0}}
				want := subtenantWireHybridSearch(t, 0, q)
				for _, shardCount := range []int{4, 8} {
					if got := subtenantWireHybridSearch(t, shardCount, q); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s group=%q K=%d shards=%d:\n got %v\nwant %v", mode, groupBy, k, shardCount, subtenantWireBrief(got), subtenantWireBrief(want))
					}
				}
			}
		}
	}
}

func subtenantWireBrief(cs []content.Candidate) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = fmt.Sprintf("%s:%.4f", c.SegmentID, c.Score)
	}
	return out
}

// subtenantWireHybridRows is subtenantWireCorpusRows with vector scores that
// disagree with the keyword scores, so fusion decides the order.
func subtenantWireHybridRows(shardCount int) (map[string][]subtenantWireRow, []subtenantWireRow) {
	placed := subtenantWireCorpusRows(shardCount)
	var all []subtenantWireRow
	for tenant, rows := range placed {
		for i := range rows {
			n := 0
			for _, c := range rows[i].segment {
				n = n*31 + int(c)
			}
			rows[i].dense = 0.3 + float64(n%61)/100
			if strings.HasPrefix(rows[i].version, "hot-") {
				rows[i].dense = 0.97 - float64(n%7)/100
			}
		}
		placed[tenant] = rows
		all = append(all, rows...)
	}
	return placed, all
}

// subtenantWireFuseGlobally is the legacy hybrid answer over every row: the
// top limit of each leg, fused once.
func subtenantWireFuseGlobally(all []subtenantWireRow, q retrieval.Request) []content.Candidate {
	limit := cmp.Or(q.K, retrieval.CandidateLimit)
	leg := func(semantic bool) map[candidateID]content.Candidate {
		rows := slices.Clone(all)
		slices.SortStableFunc(rows, func(a, b subtenantWireRow) int {
			if sa, sb := a.rank(semantic), b.rank(semantic); sa != sb {
				if sa > sb {
					return -1
				}
				return 1
			}
			if c := strings.Compare(a.segment, b.segment); c != 0 {
				return c
			}
			return strings.Compare(a.version, b.version)
		})
		pool := map[candidateID]content.Candidate{}
		for _, r := range rows[:min(len(rows), limit)] {
			score := r.score
			if semantic {
				score = 1 - (1 - r.rank(true)) // as the distance round trip computes it
			}
			keepBest(pool, content.Candidate{SegmentID: r.segment, GenerationID: subtenantWireGen, VersionID: r.version, Score: score}, false)
		}
		return pool
	}
	fused := fuseItems(leg(false), leg(true), q.Hybrid.Alpha, q.Hybrid.Fusion, false)
	fused = fused[:min(len(fused), q.K)]
	for i := range fused {
		fused[i].VersionID = ""
	}
	return fused
}

// Weaviate's hybrid fuses within one tenant. A sharded legacy generation
// reads both legs across sub-tenants and fuses once, so its answer does not
// depend on how many sub-tenants hold the rows, and the hot sub-tenant's
// true hits are never displaced by other sub-tenants' rescaled noise.
func TestSubtenantWireLegacyHybridFusesOnceAcrossSubTenants(t *testing.T) {
	for _, fusion := range []string{retrieval.FusionRelativeScore, retrieval.FusionRanked} {
		for _, k := range []int{3, 10, 40} {
			for _, alpha := range []float64{0.3, 0.7} {
				q := retrieval.Request{Query: "beacon", Mode: "hybrid", K: k, Vector: []float32{1, 0, 0},
					Hybrid: &retrieval.HybridOptions{Alpha: alpha, Fusion: fusion}}
				_, all := subtenantWireHybridRows(1)
				want := subtenantWireFuseGlobally(all, q)
				for _, shardCount := range []int{2, 4, 8} {
					rows, _ := subtenantWireHybridRows(shardCount)
					engine := &subtenantWireEngine{rows: rows}
					server := httptest.NewServer(engine)
					got, err := New(server.URL).Search(context.Background(), []retrieval.Route{subtenantWireRoute(subtenantWireGeneration(shardCount, false))}, subtenantWireScope(), q)
					server.Close()
					if err != nil {
						t.Fatal(err)
					}
					if engine.nativeHybrid != 0 {
						t.Fatalf("%d native hybrid queries reached sub-tenants", engine.nativeHybrid)
					}
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("%s K=%d alpha=%g shards=%d:\n got %v\nwant %v", fusion, k, alpha, shardCount, subtenantWireBrief(got), subtenantWireBrief(want))
					}
				}
			}
		}
	}
	// An unsharded generation keeps Weaviate's own hybrid query.
	rows, _ := subtenantWireHybridRows(0)
	engine := &subtenantWireEngine{rows: rows}
	server := httptest.NewServer(engine)
	defer server.Close()
	q := retrieval.Request{Query: "beacon", Mode: "hybrid", K: 5, Vector: []float32{1, 0, 0}}
	if _, err := New(server.URL).Search(context.Background(), []retrieval.Route{subtenantWireRoute(subtenantWireGeneration(0, false))}, subtenantWireScope(), q); err != nil {
		t.Fatal(err)
	}
	if engine.nativeHybrid != 1 {
		t.Fatalf("unsharded hybrid sent %d native queries, want 1", engine.nativeHybrid)
	}
}

// A read that bypassed the fan-out would reach one tenant: it fails instead.
func TestSubtenantWireUnshardedReadsFailLoudly(t *testing.T) {
	ctx := context.Background()
	fctx, err := withShardFanout(ctx, subtenantWireGeneration(8, true), subtenantWireOrg, subtenantWireCorpus)
	if err != nil || shardFanoutFrom(fctx) == nil {
		t.Fatalf("fan-out context: %v", err)
	}
	if tenantFrom(fctx) != tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen) {
		t.Fatal("fan-out context lost its tenant form")
	}
	s := subtenantWireStore(newFakeWeaviate())
	if _, err := s.grpcSearch(fctx, &pb.SearchRequest{Collection: InitialCollection}, "read", 1<<20, false); !errors.Is(err, errUnshardedRead) {
		t.Fatalf("gRPC read under fan-out: %v", err)
	}
	if _, err := s.call(fctx, http.MethodGet, "/v1/objects/"+InitialCollection+"/id", nil, nil); !errors.Is(err, errUnshardedRead) {
		t.Fatalf("REST object read under fan-out: %v", err)
	}
	if _, err := s.call(fctx, http.MethodGet, "/v1/schema/"+InitialCollection, nil, nil); err != nil {
		t.Fatalf("schema read under fan-out: %v", err)
	}
	// An unsharded generation carries no fan-out.
	plain, err := withShardFanout(ctx, subtenantWireGeneration(1, true), subtenantWireOrg, subtenantWireCorpus)
	if err != nil || shardFanoutFrom(plain) != nil {
		t.Fatalf("unsharded generation fanned out: %v", err)
	}
	for _, mode := range []searchBranch{{groupBy: "versionId"}, {mode: "hybrid"}} {
		if _, err := s.searchRowFields(fctx, InitialCollection, mode, filter{}, searchOrder{}, 5, true, false, nil, nil); err == nil {
			t.Fatalf("sharded %+v read was not refused", mode)
		}
	}
}

func TestSubtenantWireFailedResolutionIsNotRemembered(t *testing.T) {
	s := New("http://weaviate.invalid")
	var calls atomic.Int32
	s.GenerationShards = func(context.Context, string) (int, error) {
		if calls.Add(1) == 1 {
			return 0, errors.New("generation not visible")
		}
		return 4, nil
	}
	ctx := context.Background()
	if _, err := s.shardsByID(ctx, InitialCollection, subtenantWireGen); err == nil {
		t.Fatal("failed resolution succeeded")
	}
	for range 3 {
		if n, err := s.shardsByID(ctx, InitialCollection, subtenantWireGen); err != nil || n != 4 {
			t.Fatalf("resolution after a failure: %d, %v", n, err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("resolver called %d times, want the failure and one remembered success", n)
	}
}

func TestSubtenantWireCrossVersionVectorsTakeThePerDocumentPath(t *testing.T) {
	for _, shardCount := range []int{0, 8} {
		g := subtenantWireGeneration(shardCount, true)
		d := subtenantWireDocuments(t, g, 1)[0]
		s := subtenantWireStore(newFakeWeaviate())
		if plan, err := s.planDocument(g, subtenantWireOrg, subtenantWireCorpus, d); err != nil || plan.legacy {
			t.Fatalf("shards=%d own-Version vectors: legacy=%t, %v", shardCount, plan.legacy, err)
		}
		d.Embeddings[1].Artifact.VersionID = "another-version"
		plan, err := s.planDocument(g, subtenantWireOrg, subtenantWireCorpus, d)
		if err != nil || plan.legacy != (shardCount > 1) {
			t.Fatalf("shards=%d foreign-Version vector: legacy=%t, %v", shardCount, plan.legacy, err)
		}
	}
}

func TestSubtenantWireCoalescingWindowsArePerSubTenant(t *testing.T) {
	for _, v := range []string{"a", "b", "version-7", ""} {
		if got := coalesceShard(subtenantWireGeneration(0, true), v); got != 0 {
			t.Fatalf("unsharded window shard %d", got)
		}
		if got, want := coalesceShard(subtenantWireGeneration(8, true), v), versionShard(v, 8); got != want {
			t.Fatalf("window shard of %q = %d, want %d", v, got, want)
		}
	}
	legacy := subtenantWireGeneration(0, true)
	if allocs := testing.AllocsPerRun(100, func() { coalesceShard(legacy, "v") }); allocs != 0 {
		t.Fatalf("unsharded window key allocates %.0f", allocs)
	}
}

// subtenantWireTenantLog records the tenant of every gRPC read.
type subtenantWireTenantLog struct {
	*fakeWeaviate
	mu      sync.Mutex
	tenants []string
}

func (f *subtenantWireTenantLog) Search(ctx context.Context, req *pb.SearchRequest, opts ...grpc.CallOption) (*pb.SearchReply, error) {
	f.mu.Lock()
	f.tenants = append(f.tenants, req.GetTenant())
	f.mu.Unlock()
	return f.fakeWeaviate.Search(ctx, req, opts...)
}

func TestSubtenantWireDisplayReadsReachOnlyOwningShards(t *testing.T) {
	ctx := context.Background()
	g := subtenantWireGeneration(8, true)
	log := &subtenantWireTenantLog{fakeWeaviate: newFakeWeaviate()}
	s := subtenantWireStore(log.fakeWeaviate)
	s.grpc = log
	fctx, err := withShardFanout(withShardSlots(ctx), g, subtenantWireOrg, subtenantWireCorpus)
	if err != nil {
		t.Fatal(err)
	}
	a, b := "display-version-a", "display-version-b"
	ids := []displayRowID{
		{candidateID: candidateID{generationID: subtenantWireGen, id: "seg-a"}, versionID: a},
		{candidateID: candidateID{generationID: subtenantWireGen, id: "seg-b"}, versionID: b},
	}
	s.readDisplayRows(fctx, InitialCollection, subtenantWireOrg, ids, []string{displayPayload}, map[displayRowID]itemRow{})
	want := map[string]bool{subtenantWireTenantOf(8, a): true, subtenantWireTenantOf(8, b): true}
	if len(log.tenants) == 0 || len(log.tenants) > len(want) {
		t.Fatalf("display read reached %d tenants, want the %d owning sub-tenants", len(log.tenants), len(want))
	}
	for _, tenant := range log.tenants {
		if !want[tenant] {
			t.Fatalf("display read reached non-owning tenant %s", tenant)
		}
	}
	// Without every Version the read must cover all sub-tenants.
	log.tenants = nil
	ids[1].versionID = ""
	s.readDisplayRows(fctx, InitialCollection, subtenantWireOrg, ids, []string{displayPayload}, map[displayRowID]itemRow{})
	if len(log.tenants) != 8 {
		t.Fatalf("display read without Versions reached %d tenants, want 8", len(log.tenants))
	}
}
