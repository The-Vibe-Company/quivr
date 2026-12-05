package weaviate_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/google/uuid"
	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"
)

// A space added to an existing collection is stored as its generation's
// index setting says, and a space recorded without one is compressed with
// the default. A generation built with another setting stores the space
// under another named vector, and one search over Corpora on both
// generations still answers from both.
func TestSpaceAddedLaterGetsItsIndexSetting(t *testing.T) {
	f := newAttachFixture(t)
	space, large, rescored, centered := "example.small@1", "example.large@1", "example.rescored@1", "example.centered@1"
	before := content.Generation{ID: "generation-before", Collection: f.gen.Collection, ProfileVersion: retrieval.ProfileVersion, SpaceID: space, SourceNamespaceProjected: true, SpacesProjected: true,
		Spaces: []content.GenerationSpace{{ID: space, Metric: "cosine"},
			{ID: rescored, Metric: "cosine", Index: &content.VectorIndex{Quantization: content.QuantizationRQ8, RescoreLimit: 64}}}}
	after := content.Generation{ID: "generation-after", Collection: f.gen.Collection, ProfileVersion: retrieval.ProfileVersion, SpaceID: space, SourceNamespaceProjected: true, SpacesProjected: true,
		Spaces: []content.GenerationSpace{
			{ID: space, Metric: "cosine", Index: &content.VectorIndex{Quantization: content.QuantizationRQ1, RescoreLimit: 64}},
			{ID: large, Metric: "dot", Index: &content.VectorIndex{Quantization: content.QuantizationNone}},
			{ID: centered, Metric: "cosine", Index: &content.VectorIndex{Quantization: content.QuantizationRQ4, RescoreLimit: 40, MaxConnections: 16}},
		}}
	for _, g := range []content.Generation{before, after} {
		seg := f.segmentation(strings.TrimPrefix(g.ID, "generation-"), "harbour strike")
		seg.Segments[0].Derivation.LexicalText = "harbour strike"
		f.publish(g, seg)
	}
	if err := f.store.PublishEmbeddings(f.ctx, before, f.org, []content.EmbeddingData{spaceEmbedding(f, space, "before", smallVector(1, 4))}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PublishEmbeddings(f.ctx, after, f.org, []content.EmbeddingData{
		spaceEmbedding(f, space, "after", smallVector(2, 4)),
		spaceEmbedding(f, large, "after", smallVector(2, 6)),
		spaceEmbedding(f, centered, "after", smallVector(2, 768)),
	}); err != nil {
		t.Fatal(err)
	}

	res, err := f.store.Client.Get(f.url + "/v1/schema/" + f.gen.Collection)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		VectorConfig map[string]struct {
			VectorIndexType   string `json:"vectorIndexType"`
			VectorIndexConfig struct {
				FilterStrategy          string `json:"filterStrategy"`
				SkipDefaultQuantization bool   `json:"skipDefaultQuantization"`
				MaxConnections          int    `json:"maxConnections"`
				RQ                      struct {
					Enabled      bool `json:"enabled"`
					Bits         int  `json:"bits"`
					RescoreLimit int  `json:"rescoreLimit"`
					Centering    bool `json:"centering"`
				} `json:"rq"`
			} `json:"vectorIndexConfig"`
		} `json:"vectorConfig"`
	}
	err = json.NewDecoder(res.Body).Decode(&schema)
	res.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		name    string
		g       content.Generation
		space   string
		rq      bool
		bits    int
		rescore int
	}{
		{"recorded without a setting", before, space, true, 8, 0},
		{"rq-8 with explicit rescoring", before, rescored, true, 8, 64},
		{"rq-1 with a rescore limit", after, space, true, 1, 64},
		{"centered rq-4 with a rescore limit", after, centered, true, 4, 40},
		{"none", after, large, false, 0, 0},
	} {
		vector := f.store.VectorName(want.g, want.space)
		got, ok := schema.VectorConfig[vector]
		if !ok {
			t.Fatalf("%s: named vector %s missing from %v", want.name, vector, schema.VectorConfig)
		}
		rq := got.VectorIndexConfig.RQ
		if got.VectorIndexType != "hnsw" || got.VectorIndexConfig.FilterStrategy != "pathseer" || rq.Enabled != want.rq || (want.rq && rq.Bits != want.bits) || (want.rq && rq.RescoreLimit != want.rescore) || rq.Centering != (want.bits == 4) || got.VectorIndexConfig.SkipDefaultQuantization == want.rq {
			t.Fatalf("%s: %s index %+v, want hnsw rq=%v bits=%d rescore=%d", want.name, vector, got, want.rq, want.bits, want.rescore)
		}
		wantConnections := 32
		if want.space == centered {
			wantConnections = 16
		}
		if got.VectorIndexConfig.MaxConnections != wantConnections {
			t.Fatalf("%s: maxConnections=%d, want %d", want.name, got.VectorIndexConfig.MaxConnections, wantConnections)
		}
	}
	if f.store.VectorName(before, space) == f.store.VectorName(after, space) {
		t.Fatal("generations with different index settings share a named vector")
	}
	defaultGraph := after
	defaultGraph.Spaces = []content.GenerationSpace{{ID: centered, Index: &content.VectorIndex{Quantization: content.QuantizationRQ4, RescoreLimit: 40}}}
	if f.store.VectorName(defaultGraph, centered) == f.store.VectorName(after, centered) {
		t.Fatal("graphs with different max_connections share a named vector")
	}

	// Reopen the same populated collection as one created before the zero
	// default. Bootstrap owns only the legacy vector; the generation owns its
	// other settings. A rejected update must fail search and remain retryable.
	readSchema := func() map[string]any {
		t.Helper()
		res, err := f.store.Client.Get(f.url + "/v1/schema/" + f.gen.Collection)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var class map[string]any
		if err := json.NewDecoder(res.Body).Decode(&class); err != nil {
			t.Fatal(err)
		}
		return class
	}
	class := readSchema()
	configs := class["vectorConfig"].(map[string]any)
	defaultName := f.store.VectorName(before, space)
	centeredName := f.store.VectorName(after, centered)
	for _, name := range []string{"semantic_text_v1", defaultName} {
		config := configs[name].(map[string]any)["vectorIndexConfig"].(map[string]any)
		config["filterStrategy"] = "acorn"
		config["rq"].(map[string]any)["rescoreLimit"] = 20
	}
	body, _ := json.Marshal(class)
	req, _ := http.NewRequest("PUT", f.url+"/v1/schema/"+f.gen.Collection, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res, err = f.store.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("restore old schema: status %d", res.StatusCode)
	}
	reopened := weaviate.New(f.url, f.apiKey)
	if err := reopened.Bootstrap(f.ctx, f.gen.Collection); err != nil {
		t.Fatal(err)
	}
	configs = readSchema()["vectorConfig"].(map[string]any)
	for _, want := range []struct {
		name  string
		limit float64
	}{{"semantic_text_v1", 0}, {defaultName, 20}, {f.store.VectorName(before, rescored), 64}} {
		got := configs[want.name].(map[string]any)["vectorIndexConfig"].(map[string]any)["rq"].(map[string]any)["rescoreLimit"]
		if got != want.limit {
			t.Fatalf("bootstrap %s: rescoreLimit=%v, want %v", want.name, got, want.limit)
		}
	}
	upstream, _ := url.Parse(f.url)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	var updates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" && r.URL.Path == "/v1/schema/"+f.gen.Collection {
			switch updates.Add(1) {
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			case 2:
				// Acknowledged but unapplied: readback must catch it too.
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	f.store = weaviate.New(server.URL, f.apiKey)
	f.store.RuntimeIndex = func(key string) content.VectorIndex {
		if key == centered {
			return content.VectorIndex{Quantization: content.QuantizationRQ4, RescoreLimit: 80, MaxConnections: 32, FlatSearchCutoff: new(10000)}
		}
		return content.VectorIndex{Quantization: content.QuantizationRQ8}
	}
	scope := corpus.Scope{Organization: f.org, Corpora: []string{"*"}}
	for attempt := 0; attempt < 2; attempt++ {
		if _, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: before}}, scope,
			retrieval.Request{Query: "harbour", Mode: "semantic", Space: space, Vector: smallVector(1, 4)}); err == nil {
			t.Fatalf("search accepted failed or unapplied index setting update on attempt %d", attempt)
		}
	}

	routes := []retrieval.Route{{CorpusID: f.corpusID, Generation: before}, {CorpusID: f.corpusID, Generation: after}}
	for _, q := range []retrieval.Request{
		{Mode: "semantic", Vector: smallVector(1, 4), Space: space},
		{Mode: "hybrid", Vector: smallVector(1, 4), Space: space},
		{Mode: "lexical", Field: retrieval.FieldLexical},
	} {
		q.Query = "harbour"
		candidates, err := f.store.Search(f.ctx, routes, scope, q)
		found := map[string]bool{}
		for _, c := range candidates {
			found[c.SegmentID] = true
		}
		if err != nil || !found["before"] || !found["after"] {
			t.Fatalf("%s %s search over both generations: %+v, %v; want both segments", q.Mode, q.Field, candidates, err)
		}
	}
	configs = readSchema()["vectorConfig"].(map[string]any)
	for _, want := range []struct {
		name  string
		limit float64
	}{{"semantic_text_v1", 0}, {defaultName, 0}, {centeredName, 80}} {
		cfg := configs[want.name].(map[string]any)["vectorIndexConfig"].(map[string]any)
		if cfg["filterStrategy"] != "pathseer" || cfg["rq"].(map[string]any)["rescoreLimit"] != want.limit {
			t.Fatalf("reconciled %s: got %v, want PathSeer and rescoreLimit=%v", want.name, cfg, want.limit)
		}
	}
	centeredCfg := configs[centeredName].(map[string]any)["vectorIndexConfig"].(map[string]any)
	if centeredCfg["maxConnections"] != float64(16) || centeredCfg["flatSearchCutoff"] != float64(10000) {
		t.Fatalf("reconciled centered graph: %v, want maxConnections=16 flatSearchCutoff=10000", centeredCfg)
	}
	candidates, err := f.store.Search(f.ctx, routes[1:], scope, retrieval.Request{
		Query: "harbour", Mode: "semantic", Space: centered, Vector: smallVector(2, 768),
	})
	if err != nil || len(candidates) != 1 || candidates[0].SegmentID != "after" {
		t.Fatalf("search after centered RQ-4 reconciliation: %+v, %v", candidates, err)
	}
}

// Exercise the native wire contracts without the adapter's REST fallback.
func TestLiveVectorIndexGRPCCompatibility(t *testing.T) {
	path := os.Getenv("QUIVR_ADAPTER_CONFIG")
	if path == "" {
		t.Skip("make verify real adapters")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		URL  string `json:"weaviate_url"`
		GRPC string `json:"weaviate_grpc_address"`
		Key  string `json:"weaviate_api_key"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.GRPC == "" {
		t.Skip("the native gRPC compatibility check requires weaviate_grpc_address")
	}
	tlsSettings := outbound.TLS{}
	tlsConfig, err := tlsSettings.ForURL(cfg.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := insecure.NewCredentials()
	if tlsConfig != nil {
		transport = credentials.NewTLS(tlsConfig)
	}
	conn, err := grpc.NewClient(cfg.GRPC, grpc.WithTransportCredentials(transport))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := pb.NewWeaviateClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if cfg.Key != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+cfg.Key)
	}
	store := weaviate.New(cfg.URL, cfg.Key)
	collection := "QuivrGRPCVector" + strings.ReplaceAll(uuid.NewString(), "-", "")
	schemaURL := strings.TrimRight(cfg.URL, "/") + "/v1/schema"
	schema, err := json.Marshal(map[string]any{
		"class": collection, "vectorizer": "none", "vectorIndexType": "hnsw",
		"invertedIndexConfig": map[string]any{"indexNullState": true},
		"properties": []map[string]any{
			{"name": "versionId", "dataType": []string{"text"}, "tokenization": "field"},
			{"name": "title", "dataType": []string{"text"}},
			{"name": "acceptedAt", "dataType": []string{"date"}, "indexFilterable": false, "indexRangeFilters": true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := store.Client.Post(schemaURL, "application/json", bytes.NewReader(schema))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create gRPC fixture: %s", resp.Status)
	}
	t.Cleanup(func() {
		req, err := http.NewRequest(http.MethodDelete, schemaURL+"/"+collection, nil)
		if err != nil {
			t.Error(err)
			return
		}
		if res, err := store.Client.Do(req); err != nil {
			t.Error(err)
		} else {
			res.Body.Close()
		}
	})
	const early, late = "2026-01-01T00:00:00Z", "2026-02-01T00:00:00Z"
	input := []struct {
		version, title, acceptedAt string
		vector                     []float32
	}{
		{"version-a", "ferry", early, []float32{1, 0, 0, 0}},
		{"version-a", "ferry port", late, []float32{0.8, 0.6, 0, 0}},
		{"version-b", "lighthouse", "", []float32{0, 1, 0, 0}},
	}
	var batch pb.BatchObjectsRequest
	var ids []uuid.UUID
	for _, row := range input {
		id := uuid.New()
		ids = append(ids, id)
		props := &structpb.Struct{Fields: map[string]*structpb.Value{
			"versionId": structpb.NewStringValue(row.version),
			"title":     structpb.NewStringValue(row.title),
		}}
		if row.acceptedAt != "" {
			props.Fields["acceptedAt"] = structpb.NewStringValue(row.acceptedAt)
		}
		vector, err := content.VectorBytes(row.vector)
		if err != nil {
			t.Fatal(err)
		}
		batch.Objects = append(batch.Objects, &pb.BatchObject{
			Collection: collection, Uuid: id.String(), VectorBytes: vector,
			Properties: &pb.BatchObject_Properties{NonRefProperties: props},
		})
	}
	if reply, err := client.BatchObjects(ctx, &batch); err != nil || len(reply.GetErrors()) != 0 {
		t.Fatalf("BatchObjects: %v, %v", reply.GetErrors(), err)
	}

	search := func(req *pb.SearchRequest) *pb.SearchReply {
		t.Helper()
		req.Collection, req.Uses_127Api, req.Limit = collection, true, 10
		req.Metadata = &pb.MetadataRequest{Uuid: true}
		reply, err := client.Search(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	resultID := func(row *pb.SearchResult) uuid.UUID {
		t.Helper()
		if raw := row.GetMetadata().GetIdAsBytes(); len(raw) != 0 {
			id, err := uuid.FromBytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			return id
		}
		id, err := uuid.Parse(row.GetMetadata().GetId())
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	vectors := []*pb.Vectors{{Type: pb.Vectors_VECTOR_TYPE_SINGLE_FP32, VectorBytes: batch.Objects[0].VectorBytes}}
	groups := search(&pb.SearchRequest{
		NearVector: &pb.NearVector{Vectors: vectors},
		GroupBy:    &pb.GroupBy{Path: []string{"versionId"}, NumberOfGroups: 2, ObjectsPerGroup: 1},
	}).GetGroupByResults()
	if len(groups) != 2 || groups[0].GetName() != "version-a" || groups[1].GetName() != "version-b" ||
		len(groups[0].GetObjects()) != 1 || resultID(groups[0].GetObjects()[0]) != ids[0] {
		t.Fatalf("GroupBy did not return the best passage for each version: %v", groups)
	}
	hybrid := search(&pb.SearchRequest{HybridSearch: &pb.Hybrid{
		Query: "ferry", Properties: []string{"title"}, Vectors: vectors, Alpha: 0.5,
		FusionType: pb.Hybrid_FUSION_TYPE_RELATIVE_SCORE,
	}}).GetResults()
	if len(hybrid) == 0 || !slices.Contains(ids[:2], resultID(hybrid[0])) {
		t.Fatalf("hybrid search did not return a ferry passage first: %v", hybrid)
	}
	target := &pb.FilterTarget{Target: &pb.FilterTarget_Property{Property: "acceptedAt"}}
	isNull := &pb.Filters{Operator: pb.Filters_OPERATOR_IS_NULL, Target: target, TestValue: &pb.Filters_ValueBoolean{ValueBoolean: true}}
	dateRange := &pb.Filters{Operator: pb.Filters_OPERATOR_GREATER_THAN, Target: target, TestValue: &pb.Filters_ValueText{ValueText: early}}
	for _, tc := range []struct {
		filter *pb.Filters
		want   uuid.UUID
	}{{isNull, ids[2]}, {dateRange, ids[1]}} {
		rows := search(&pb.SearchRequest{Filters: tc.filter}).GetResults()
		if len(rows) != 1 || resultID(rows[0]) != tc.want {
			t.Errorf("%s: want %s, got %v", tc.filter.GetOperator(), tc.want, rows)
		}
	}
	deleted, err := client.BatchDelete(ctx, &pb.BatchDeleteRequest{Collection: collection, Filters: isNull})
	if err != nil || deleted.GetMatches() != 1 || deleted.GetSuccessful() != 1 || deleted.GetFailed() != 0 {
		t.Fatalf("BatchDelete: %v, %v", deleted, err)
	}
	if rows := search(&pb.SearchRequest{Filters: isNull}).GetResults(); len(rows) != 0 {
		t.Fatalf("deleted null-date object is still visible: %v", rows)
	}
}
