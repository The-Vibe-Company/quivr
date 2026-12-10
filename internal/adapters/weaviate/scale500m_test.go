package weaviate

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
)

// weaviateScale500mHNSW decodes the HNSW settings a named vector declares.
func weaviateScale500mHNSW(t *testing.T, vector map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(vector)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	config := hnswQueryConfig(decoded)
	if config == nil {
		t.Fatalf("vector %v declares no HNSW index", decoded)
	}
	return config
}

// HNSW build and memory settings reach a newly created graph only when an
// index records them. TestVectorNamesFromV211 owns their absence from the
// named-vector identity.
func TestVectorConfigHNSWBuildSettings(t *testing.T) {
	plain := weaviateScale500mHNSW(t, vectorConfig("cosine", &content.VectorIndex{Quantization: content.QuantizationRQ8}, filterPathseer, false))
	for _, key := range []string{"maxConnections", "efConstruction", "vectorCacheMaxObjects"} {
		if _, ok := plain[key]; ok {
			t.Errorf("default index declares %s = %v, want the database default", key, plain[key])
		}
	}
	if plain["flatSearchCutoff"] != float64(defaultFlatSearchCutoff) {
		t.Errorf("default flatSearchCutoff = %v, want %d", plain["flatSearchCutoff"], defaultFlatSearchCutoff)
	}

	tuned := content.VectorIndex{Quantization: content.QuantizationRQ1, MaxConnections: 16, EFConstruction: 96, FlatSearchCutoff: 15000, VectorCacheMaxObjects: 3_000_000_000}
	config := weaviateScale500mHNSW(t, vectorConfig("cosine", &tuned, filterPathseer, true))
	for key, want := range map[string]float64{"maxConnections": 16, "efConstruction": 96, "flatSearchCutoff": 15000, "vectorCacheMaxObjects": 3_000_000_000} {
		if config[key] != want {
			t.Errorf("%s = %v, want %v", key, config[key], want)
		}
	}

}

// New RQ-4 graphs are centered, and new RQ-1 graphs too on a server known to
// run 1.41 or later; an RQ-1 graph created before centering keeps its format
// and its rescore limit stays tunable.
func TestVectorConfigCentersRQ1(t *testing.T) {
	for _, tc := range []struct {
		quantization string
		bits         float64
	}{{content.QuantizationRQ1, 1}, {content.QuantizationRQ4, 4}} {
		config := weaviateScale500mHNSW(t, vectorConfig("cosine", &content.VectorIndex{Quantization: tc.quantization}, filterPathseer, true))
		rq, _ := config["rq"].(map[string]any)
		if rq["bits"] != tc.bits || rq["centering"] != true {
			t.Errorf("%s rq = %v, want centered %v-bit", tc.quantization, rq, tc.bits)
		}
	}
	older := weaviateScale500mHNSW(t, vectorConfig("cosine", &content.VectorIndex{Quantization: content.QuantizationRQ1}, filterPathseer, false))
	if rq, _ := older["rq"].(map[string]any); rq["bits"] != float64(1) || rq["centering"] != nil {
		t.Errorf("rq-1 before 1.41 = %v, want uncentered 1-bit", rq)
	}
	rq4On140 := weaviateScale500mHNSW(t, vectorConfig("cosine", &content.VectorIndex{Quantization: content.QuantizationRQ4}, filterPathseer, false))
	if rq, _ := rq4On140["rq"].(map[string]any); rq["bits"] != float64(4) || rq["centering"] != true {
		t.Errorf("rq-4 on 1.40 = %v, want centered 4-bit", rq)
	}
	rq8 := weaviateScale500mHNSW(t, vectorConfig("cosine", &content.VectorIndex{Quantization: content.QuantizationRQ8}, filterPathseer, true))
	if rq, _ := rq8["rq"].(map[string]any); rq["centering"] != nil {
		t.Errorf("rq-8 rq = %v, want no centering", rq)
	}

	index := &content.VectorIndex{Quantization: content.QuantizationRQ1, RescoreLimit: 256}
	existing := map[string]any{"vectorIndexType": "hnsw", "vectorIndexConfig": map[string]any{
		"rq": map[string]any{"enabled": true, "bits": float64(1), "rescoreLimit": float64(512)},
	}}
	if _, limit, ok := rqSetting(existing, index); !ok || limit != 256 {
		t.Fatalf("uncentered rq-1 graph: match=%v limit=%d, want a tunable match with limit 256", ok, limit)
	}
}

// PathSeer requires Weaviate 1.40+, while centered RQ-1 requires 1.41+.
// Servers on 1.40.x reject centering on 1-bit RQ, so Bootstrap and ensureVectors
// gate RQ-1 centering on 1.41+ independently of PathSeer.
func TestRQ1CenteringVersionGate(t *testing.T) {
	for _, tc := range []struct {
		name          string
		version       string
		wantFilter    string
		wantRQ1Center bool
		rejectRQ1Cent bool
	}{
		{name: "1.39 uses acorn and uncentered rq-1", version: "1.39.14", wantFilter: filterAcorn, wantRQ1Center: false, rejectRQ1Cent: true},
		{name: "1.40 uses pathseer and uncentered rq-1", version: "1.40.8", wantFilter: filterPathseer, wantRQ1Center: false, rejectRQ1Cent: true},
		{name: "1.41 uses pathseer and centered rq-1", version: "1.41.0", wantFilter: filterPathseer, wantRQ1Center: true, rejectRQ1Cent: false},
		{name: "unknown metadata falls back to acorn and uncentered rq-1", version: "", wantFilter: filterAcorn, wantRQ1Center: false, rejectRQ1Cent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var schema map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/meta":
					if tc.version == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"version": tc.version})
				case r.Method == http.MethodGet && r.URL.Path == "/v1/schema/VersionGate":
					if schema == nil {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(schema)
				case (r.Method == http.MethodPost && r.URL.Path == "/v1/schema") || (r.Method == http.MethodPut && r.URL.Path == "/v1/schema/VersionGate"):
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.rejectRQ1Cent {
						configs, _ := body["vectorConfig"].(map[string]any)
						for _, raw := range configs {
							rq, _ := hnswQueryConfig(raw)["rq"].(map[string]any)
							if rq["enabled"] == true && rq["bits"] == float64(1) && rq["centering"] == true {
								w.WriteHeader(http.StatusUnprocessableEntity)
								return
							}
						}
					}
					schema = body
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			store := New(server.URL)
			store.DefaultIndex = &content.VectorIndex{Quantization: content.QuantizationRQ1, RescoreLimit: 64}
			if err := store.Bootstrap(context.Background(), "VersionGate"); err != nil {
				t.Fatalf("Bootstrap: %v", err)
			}
			mu.Lock()
			legacyCfg := hnswQueryConfig(schema["vectorConfig"].(map[string]any)[legacyVector])
			mu.Unlock()
			legacyRQ, _ := legacyCfg["rq"].(map[string]any)
			if legacyCfg["filterStrategy"] != tc.wantFilter || (legacyRQ["centering"] == true) != tc.wantRQ1Center {
				t.Errorf("Bootstrap legacy rq-1 = %v, want filterStrategy=%s centering=%v", legacyCfg, tc.wantFilter, tc.wantRQ1Center)
			}
			// Reopen with a fresh store to ensure ensureVectors probes 1.41+
			// even when the existing collection already proves PathSeer (1.40+).
			reopened := New(server.URL)
			g := content.Generation{
				ID: "gen-after", Collection: "VersionGate", SpaceID: "example.small@1", SpacesProjected: true,
				Spaces: []content.GenerationSpace{
					{ID: "example.small@1", Metric: "cosine", Index: &content.VectorIndex{Quantization: content.QuantizationRQ1, RescoreLimit: 64}},
					{ID: "example.centered@1", Metric: "cosine", Index: &content.VectorIndex{Quantization: content.QuantizationRQ4, RescoreLimit: 40}},
				},
			}
			if err := reopened.ensureVectors(context.Background(), g); err != nil {
				t.Fatalf("ensureVectors: %v", err)
			}
			mu.Lock()
			configs := schema["vectorConfig"].(map[string]any)
			rq1Cfg := hnswQueryConfig(configs[reopened.VectorName(g, "example.small@1")])
			rq4Cfg := hnswQueryConfig(configs[reopened.VectorName(g, "example.centered@1")])
			mu.Unlock()
			if rq1Cfg["filterStrategy"] != tc.wantFilter {
				t.Errorf("rq-1 filterStrategy = %v, want %s", rq1Cfg["filterStrategy"], tc.wantFilter)
			}
			rq1, _ := rq1Cfg["rq"].(map[string]any)
			if gotCenter := rq1["centering"] == true; gotCenter != tc.wantRQ1Center {
				t.Errorf("rq-1 centering = %v (rq=%v), want %v", gotCenter, rq1, tc.wantRQ1Center)
			}
			rq4, _ := rq4Cfg["rq"].(map[string]any)
			if rq4["bits"] != float64(4) || rq4["centering"] != true {
				t.Errorf("rq-4 = %v, want centered 4-bit", rq4)
			}
		})
	}
}

// A new collection keeps segmentationId for hydration without a filter
// index; the identifiers queries filter on stay filterable.
func TestBootstrapSegmentationIDNotFilterable(t *testing.T) {
	var mu sync.Mutex
	var created map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/meta":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "1.40.8"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/schema":
			mu.Lock()
			defer mu.Unlock()
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	if err := New(server.URL).Bootstrap(context.Background(), "ScaleSchemaTest"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := map[string]bool{"segmentationId": false, "segmentId": true, "versionId": true, "organization": true, "corpusId": true, "generationId": true}
	properties, _ := created["properties"].([]any)
	for _, raw := range properties {
		property, _ := raw.(map[string]any)
		name, _ := property["name"].(string)
		filterable, check := want[name]
		if !check {
			continue
		}
		if property["indexFilterable"] != filterable {
			t.Errorf("property %s indexFilterable = %v, want %v", name, property["indexFilterable"], filterable)
		}
		delete(want, name)
	}
	if len(want) != 0 {
		t.Fatalf("missing properties %v in %v", want, properties)
	}
}

// Schema and tenant changes get at least the control-plane timeout; reads,
// data requests, a longer timeout and an unbounded client stay as configured.
func TestControlPlaneTimeout(t *testing.T) {
	store := New("http://weaviate.invalid")
	for _, tc := range []struct {
		method, path string
		want         time.Duration
	}{
		{http.MethodPost, "/v1/schema", controlPlaneTimeout},
		{http.MethodPut, "/v1/schema/Example", controlPlaneTimeout},
		{http.MethodPost, "/v1/schema/Example/properties", controlPlaneTimeout},
		{http.MethodPost, tenantsPath("Example"), controlPlaneTimeout},
		{http.MethodDelete, tenantsPath("Example"), controlPlaneTimeout},
		{http.MethodGet, "/v1/schema/Example", store.Client.Timeout},
		{http.MethodHead, tenantsPath("Example") + "/tenant", store.Client.Timeout},
		{http.MethodPost, "/v1/graphql", store.Client.Timeout},
	} {
		if got := store.controlPlaneClient(tc.method, tc.path).Timeout; got != tc.want {
			t.Errorf("%s %s timeout = %s, want %s", tc.method, tc.path, got, tc.want)
		}
	}
	if store.Client.Timeout >= controlPlaneTimeout {
		t.Fatalf("read timeout %s already exceeds the control-plane floor", store.Client.Timeout)
	}
	for _, timeout := range []time.Duration{0, 2 * controlPlaneTimeout} {
		store.Client.Timeout = timeout
		if got := store.controlPlaneClient(http.MethodPost, "/v1/schema").Timeout; got != timeout {
			t.Errorf("configured timeout %s became %s", timeout, got)
		}
	}
}

func TestGRPCPoolSizeOption(t *testing.T) {
	for _, tc := range []struct {
		size, want int
		err        bool
	}{{0, defaultGRPCPoolSize, false}, {1, 1, false}, {maxGRPCPoolSize, maxGRPCPoolSize, false}, {-1, 0, true}, {maxGRPCPoolSize + 1, 0, true}} {
		got, err := GRPCOptions{PoolSize: tc.size}.poolSize()
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("pool size %d = %d, %v; want %d, error=%v", tc.size, got, err, tc.want, tc.err)
		}
	}
	if _, _, err := NewWithGRPCOptions("http://127.0.0.1:1", "127.0.0.1:50051", outbound.TLS{}, GRPCOptions{PoolSize: -1}); !errors.Is(err, ErrGRPCPoolSize) {
		t.Fatalf("invalid pool size error = %v", err)
	}
	store, closeStore, err := NewWithGRPCOptions("http://127.0.0.1:1", "127.0.0.1:50051", outbound.TLS{}, GRPCOptions{PoolSize: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore()
	client := store.grpc.(*grpcPooledClient)
	if len(client.pool.conns) != 3 || len(client.bulkPool.conns) != 3 {
		t.Fatalf("pools of %d and %d connections, want 3", len(client.pool.conns), len(client.bulkPool.conns))
	}
}

// weaviateScale500mNode is one cluster node that counts the searches it serves.
type weaviateScale500mNode struct {
	pb.UnimplementedWeaviateServer
	searches atomic.Int64
}

func (n *weaviateScale500mNode) Search(context.Context, *pb.SearchRequest) (*pb.SearchReply, error) {
	n.searches.Add(1)
	return &pb.SearchReply{}, nil
}

func weaviateScale500mServe(t *testing.T) (*weaviateScale500mNode, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	node := &weaviateScale500mNode{}
	server := grpc.NewServer()
	pb.RegisterWeaviateServer(server, node)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return node, listener.Addr().String()
}

// One pooled connection to a target resolving to several nodes, like a
// headless multi-node service, sends calls to every node instead of pinning
// them to the first address.
func TestGRPCConnPoolBalancesAcrossResolvedNodes(t *testing.T) {
	first, firstAddr := weaviateScale500mServe(t)
	second, secondAddr := weaviateScale500mServe(t)
	scheme := "scale500m" + strconv.FormatInt(time.Now().UnixNano(), 36)
	r := manual.NewBuilderWithScheme(scheme)
	r.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: firstAddr}, {Addr: secondAddr}}})
	resolver.Register(r)

	pool, err := newGRPCConnPool(scheme+":///weaviate-headless:50051", nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, conn := range pool.conns {
			_ = conn.Close()
		}
	}()
	client := pb.NewWeaviateClient(pool)
	// The bound only fails a pinned connection; a balanced one returns as
	// soon as both nodes are ready.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for first.searches.Load() == 0 || second.searches.Load() == 0 {
		if _, err := client.Search(ctx, &pb.SearchRequest{}, grpc.WaitForReady(true)); err != nil {
			t.Fatalf("searches served %d and %d before %v; want both nodes", first.searches.Load(), second.searches.Load(), err)
		}
	}
}
