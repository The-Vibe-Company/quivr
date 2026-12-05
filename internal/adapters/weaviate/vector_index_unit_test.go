package weaviate_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Schema creation and in-place reconciliation preserve the zero rq-8 default
// while honoring opt-in rescoreLimit and HNSW ef on both Bootstrap and named vectors.
func TestVectorIndexSchemaSerializationAndReconciliation(t *testing.T) {
	var mu sync.Mutex
	var schema map[string]any
	var puts int
	version := "1.39.14"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/meta":
			if version == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"version": version})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/schema/IndexConfigTest":
			if schema == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(schema)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/schema":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			schema = body
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPut && r.URL.Path == "/v1/schema/IndexConfigTest":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			schema = body
			puts++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/graphql":
			_, _ = w.Write([]byte(`{"data":{"Get":{"IndexConfigTest":[]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	// 1. Default store creates legacy semantic_text_v1 with rq-8 rescoreLimit=0 and no ef override.
	store := weaviate.New(server.URL)
	if err := store.Bootstrap(context.Background(), "IndexConfigTest"); err != nil {
		t.Fatalf("default bootstrap failed: %v", err)
	}
	legacyCfg := func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		vc := schema["vectorConfig"].(map[string]any)["semantic_text_v1"].(map[string]any)
		return vc["vectorIndexConfig"].(map[string]any)
	}
	if cfg := legacyCfg(); cfg["rq"].(map[string]any)["rescoreLimit"] != float64(0) || cfg["ef"] != nil {
		t.Fatalf("default legacy vectorIndexConfig = %v; want rq.rescoreLimit=0 and omitted ef", cfg)
	}

	if cfg := legacyCfg(); cfg["filterStrategy"] != "acorn" || cfg["flatSearchCutoff"] != float64(40000) {
		t.Fatalf("default HNSW config = %v, want ACORN and a flat cutoff of 40000", cfg)
	}
	mu.Lock()
	declared := schema["properties"].([]any)
	mu.Unlock()
	wantSearchable := map[string]bool{"title": true, "body": true, "lexicalText": true, "versionId": false}
	for _, entry := range declared {
		config := entry.(map[string]any)
		name := config["name"].(string)
		searchable, required := wantSearchable[name]
		if required {
			if config["indexFilterable"] != !searchable || config["indexSearchable"] != searchable {
				t.Errorf("schema property %q = %v, want indexSearchable=%t and indexFilterable=%t", name, config, searchable, !searchable)
			}
			delete(wantSearchable, name)
		}
	}
	if len(wantSearchable) != 0 {
		t.Errorf("missing schema properties: %v", wantSearchable)
	}

	mu.Lock()
	version = ""
	mu.Unlock()
	if err := store.Bootstrap(context.Background(), "IndexConfigTest"); err != nil {
		t.Fatalf("bootstrap with unavailable server metadata: %v", err)
	}
	if cfg := legacyCfg(); cfg["filterStrategy"] != "acorn" {
		t.Fatalf("missing server metadata changed the existing filter strategy: %v", cfg)
	}

	// 2. After the server upgrade, reconcile the existing ACORN index in place.
	oldLegacy := legacyCfg()
	mu.Lock()
	version = "1.40.8"
	delete(oldLegacy, "filterStrategy")
	mu.Unlock()
	optIn := weaviate.New(server.URL)
	optIn.DefaultIndex = &content.VectorIndex{Quantization: content.QuantizationRQ8, RescoreLimit: 200, EF: 128, FlatSearchCutoff: new(0)}
	if err := optIn.Bootstrap(context.Background(), "IndexConfigTest"); err != nil {
		t.Fatalf("opt-in bootstrap reconciliation failed: %v", err)
	}
	if cfg := legacyCfg(); cfg["rq"].(map[string]any)["rescoreLimit"] != float64(200) || cfg["ef"] != float64(128) || cfg["filterStrategy"] != "pathseer" || cfg["flatSearchCutoff"] != float64(0) {
		t.Fatalf("reconciled legacy vectorIndexConfig = %v, want rq.rescoreLimit=200 ef=128 filterStrategy=pathseer flatSearchCutoff=0", cfg)
	}

	// 3. Named vector added via Search(ensureVectors) serializes rescoreLimit and ef,
	// and reconciles ef in place when the recorded index setting changes.
	space := "example.space@1"
	gen := content.Generation{
		ID: "gen-1", Collection: "IndexConfigTest", SpaceID: space, SpacesProjected: true,
		Spaces: []content.GenerationSpace{{
			ID: space, Metric: "cosine",
			Index: &content.VectorIndex{Quantization: content.QuantizationRQ4, RescoreLimit: 64, EF: 256},
		}},
	}
	scope := corpus.Scope{Organization: "org-1", Corpora: []string{"*"}}
	if _, err := optIn.Search(context.Background(), []retrieval.Route{{CorpusID: "c1", Generation: gen}}, scope,
		retrieval.Request{Query: "test", Mode: "semantic", Space: space, Vector: []float32{1, 0}}); err != nil {
		t.Fatalf("semantic search ensureVectors failed: %v", err)
	}
	vecName := optIn.VectorName(gen, space)
	mu.Lock()
	namedCfg := schema["vectorConfig"].(map[string]any)[vecName].(map[string]any)["vectorIndexConfig"].(map[string]any)
	mu.Unlock()
	rq := namedCfg["rq"].(map[string]any)
	if rq["enabled"] != true || rq["bits"] != float64(4) || rq["centering"] != true || rq["rescoreLimit"] != float64(64) || namedCfg["ef"] != float64(256) || namedCfg["filterStrategy"] != "pathseer" {
		t.Fatalf("named vectorIndexConfig = %v; want centered RQ-4 with rescoreLimit=64 ef=256 filterStrategy=pathseer", namedCfg)
	}

	// Reopen store with a higher EF on the same named vector and verify in-place PUT reconciliation.
	mu.Lock()
	delete(namedCfg, "filterStrategy")
	mu.Unlock()
	reopened := weaviate.New(server.URL)
	reopened.RuntimeIndex = func(string) content.VectorIndex {
		return content.VectorIndex{Quantization: content.QuantizationRQ4, RescoreLimit: 80, EF: 512}
	}
	if _, err := reopened.Search(context.Background(), []retrieval.Route{{CorpusID: "c1", Generation: gen}}, scope,
		retrieval.Request{Query: "test", Mode: "semantic", Space: space, Vector: []float32{1, 0}}); err != nil {
		t.Fatalf("reconciled semantic search failed: %v", err)
	}
	mu.Lock()
	namedCfg = schema["vectorConfig"].(map[string]any)[vecName].(map[string]any)["vectorIndexConfig"].(map[string]any)
	gotPuts := puts
	mu.Unlock()
	if namedCfg["ef"] != float64(512) || namedCfg["rq"].(map[string]any)["rescoreLimit"] != float64(80) || namedCfg["filterStrategy"] != "pathseer" || gotPuts < 3 {
		t.Fatalf("after reconciliation: cfg=%v puts=%d; want ef=512 rescoreLimit=80 filterStrategy=pathseer", namedCfg, gotPuts)
	}

	// Resetting EF back to 0 clears the explicit ef override cleanly.
	resetStore := weaviate.New(server.URL)
	gen.Spaces[0].Index.EF = 0
	if _, err := resetStore.Search(context.Background(), []retrieval.Route{{CorpusID: "c1", Generation: gen}}, scope,
		retrieval.Request{Query: "test", Mode: "semantic", Space: space, Vector: []float32{1, 0}}); err != nil {
		t.Fatalf("reset ef=0 semantic search failed: %v", err)
	}
	mu.Lock()
	namedCfg = schema["vectorConfig"].(map[string]any)[vecName].(map[string]any)["vectorIndexConfig"].(map[string]any)
	mu.Unlock()
	if _, hasEF := namedCfg["ef"]; hasEF {
		t.Fatalf("after ef=0 reset: cfg=%v; want ef override removed", namedCfg)
	}

	// An existing PathSeer graph proves support even when metadata is unavailable.
	mu.Lock()
	version = ""
	mu.Unlock()
	added := gen
	added.Spaces = append([]content.GenerationSpace{{ID: "example.added@1", Metric: "cosine"}}, gen.Spaces...)
	reloaded := weaviate.New(server.URL)
	if _, err := reloaded.Search(context.Background(), []retrieval.Route{{CorpusID: "c1", Generation: added}}, scope,
		retrieval.Request{Query: "test", Mode: "semantic", Space: space, Vector: []float32{1, 0}}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	configs := schema["vectorConfig"].(map[string]any)
	addedCfg := configs[reloaded.VectorName(added, "example.added@1")].(map[string]any)["vectorIndexConfig"].(map[string]any)
	mu.Unlock()
	if addedCfg["filterStrategy"] != "pathseer" {
		t.Fatalf("new graph in a PathSeer collection: %v", addedCfg)
	}

	// Centering is immutable. Reject drift in the stored graph format.
	mu.Lock()
	configs[vecName].(map[string]any)["vectorIndexConfig"].(map[string]any)["rq"].(map[string]any)["centering"] = false
	mu.Unlock()
	drifted := weaviate.New(server.URL)
	_, err := drifted.Search(context.Background(), []retrieval.Route{{CorpusID: "c1", Generation: gen}}, scope,
		retrieval.Request{Query: "test", Mode: "semantic", Space: space, Vector: []float32{1, 0}})
	if err == nil || !strings.Contains(err.Error(), "requires centered RQ-4") {
		t.Fatalf("search on a non-centered RQ-4 graph: %v", err)
	}
}
