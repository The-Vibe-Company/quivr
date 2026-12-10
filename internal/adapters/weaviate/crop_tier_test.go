package weaviate

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	pb "github.com/weaviate/weaviate/grpc/generated/protocol/v1"
	"google.golang.org/grpc"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

const cropTierLabel = "visual_crop_tl"

// cropTierGeneration is a modality-projected generation of the subtenant
// wire fixtures whose space records index, with shardCount sub-tenants.
func cropTierGeneration(shardCount int, crop *content.VectorIndex) content.Generation {
	g := subtenantWireGeneration(shardCount, true)
	g.ModalityProjected = true
	g.Spaces[0].Index = &content.VectorIndex{Quantization: content.QuantizationRQ4, MaxConnections: 24, ShardCount: shardCount, Crop: crop}
	return g
}

func cropTierIndex() *content.VectorIndex {
	return &content.VectorIndex{Quantization: content.QuantizationRQ1, MaxConnections: 16}
}

// The crop tier is opt-in: a recorded index without it, or a generation that
// writes no region labels, keeps the legacy single graph and its name. The
// external keys are literal, so a renamed key fails here.
func TestCropTierNamedVectors(t *testing.T) {
	const space = "example.space@1"
	store := &Store{LegacySpace: "builtin@1"}
	for _, tc := range []struct {
		generation    string
		primary, crop string
	}{
		{`{"SpacesProjected":true,"ModalityProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-8"}}]}`, "s_f3e618503db3ff7d92bfc45b", ""},
		// Without region labels nothing routes to a crop tier.
		{`{"SpacesProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-8","crop":{"quantization":"rq-1"}}}]}`, "s_f3e618503db3ff7d92bfc45b", ""},
		{`{"SpacesProjected":true,"ModalityProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-8","crop":{"quantization":"rq-1"}}}]}`, "s_f52f914c3b03ec3acaf8ec57", "c_05dfb76a822fb0759a6d30d5"},
		// Build settings never name a graph.
		{`{"SpacesProjected":true,"ModalityProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-8","max_connections":24,"crop":{"quantization":"rq-1","max_connections":16,"initial_rescore_limit":64}}}]}`, "s_f52f914c3b03ec3acaf8ec57", "c_05dfb76a822fb0759a6d30d5"},
		{`{"SpacesProjected":true,"ModalityProjected":true,"spaces":[{"id":"example.space@1","index":{"quantization":"rq-4","crop":{"quantization":"rq-8"}}}]}`, "s_069440fbcfcdfaf0cbe327f8", "c_7f300a47d179771a0e913aa9"},
	} {
		var g content.Generation
		if err := json.Unmarshal([]byte(tc.generation), &g); err != nil {
			t.Fatal(err)
		}
		if got := store.VectorName(g, space); got != tc.primary {
			t.Errorf("VectorName for %s = %s, want %s", tc.generation, got, tc.primary)
		}
		if got := cropVectorName(g, space); got != tc.crop {
			t.Errorf("cropVectorName for %s = %s, want %s", tc.generation, got, tc.crop)
		}
	}
	raw, err := json.Marshal(content.VectorIndex{Quantization: content.QuantizationRQ8})
	if err != nil || string(raw) != `{"quantization":"rq-8"}` {
		t.Fatalf("index without a crop tier = %s, %v; want the legacy JSON", raw, err)
	}
}

// cropTierDocuments are the wire documents with the second segment of each
// a labelled visual crop.
func cropTierDocuments(t *testing.T, g content.Generation) []retrieval.DocumentProjection {
	docs := subtenantWireDocuments(t, g, 12)
	for i := range docs {
		docs[i].Segmentation.Segments[1].Derivation.Region = &content.ImageRegion{X: 0, Y: 0, Width: 0.5, Height: 0.5, Label: cropTierLabel}
	}
	return docs
}

// checkCropTierVectors fails unless every labelled segment stores its vector
// in the crop vector alone and every other segment in the primary vector.
func checkCropTierVectors(t *testing.T, f *fakeWeaviate, primary, crop string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	placed := map[string]int{}
	for _, object := range f.objects {
		vectors := object.message.GetVectors()
		if len(vectors) == 0 {
			continue
		}
		want := primary
		if object.props[regionLabelProperty].GetTextValue() != "" {
			want = crop
		}
		if len(vectors) != 1 || vectors[0].GetName() != want {
			t.Fatalf("segment %s stores vectors %v, want only %s", object.props["segmentId"].GetTextValue(), vectors, want)
		}
		placed[want]++
	}
	if placed[primary] == 0 || placed[crop] == 0 || placed[primary] != placed[crop] {
		t.Fatalf("vectors placed %v, want as many primary as crop vectors", placed)
	}
}

// A crop-tier generation writes crops to the crop vector and every other
// segment to the primary vector, through both write paths and in every
// sub-tenant, and a replay verifies those placements without any write.
func TestCropTierWritesRouteByRegionLabel(t *testing.T) {
	ctx := context.Background()
	for _, shardCount := range []int{0, 4} {
		for _, path := range []string{"attach", "documents"} {
			t.Run(fmt.Sprintf("%s/shards=%d", path, shardCount), func(t *testing.T) {
				g := cropTierGeneration(shardCount, cropTierIndex())
				primary, crop := (&Store{}).VectorName(g, subtenantWireSpace), cropVectorName(g, subtenantWireSpace)
				docs := cropTierDocuments(t, g)
				f := newFakeWeaviate()
				s, _, rest := ztAttachStore(f)
				publish := func() {
					t.Helper()
					if path == "documents" {
						if err := s.PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
							t.Fatal(err)
						}
						return
					}
					batch := make([][]content.EmbeddingData, len(docs))
					for i, d := range docs {
						batch[i] = d.Embeddings
					}
					for i, err := range s.PublishEmbeddingsBatch(ctx, g, subtenantWireOrg, batch) {
						if err != nil {
							t.Fatalf("document %d: %v", i, err)
						}
					}
				}
				if path == "attach" {
					for _, d := range docs {
						if err := s.Publish(ctx, g, subtenantWireOrg, subtenantWireCorpus, d.Namespace, d.Version, d.Segmentation); err != nil {
							t.Fatal(err)
						}
					}
				}
				publish()
				checkCropTierVectors(t, f, primary, crop)
				var schema struct {
					VectorConfig map[string]struct {
						VectorIndexConfig struct {
							MaxConnections int            `json:"maxConnections"`
							RQ             map[string]any `json:"rq"`
						} `json:"vectorIndexConfig"`
					} `json:"vectorConfig"`
				}
				if err := json.Unmarshal(rest.schema.classes[g.Collection], &schema); err != nil {
					t.Fatal(err)
				}
				p, c := schema.VectorConfig[primary].VectorIndexConfig, schema.VectorConfig[crop].VectorIndexConfig
				if len(schema.VectorConfig) != 2 || p.MaxConnections != 24 || p.RQ["bits"] != float64(4) || c.MaxConnections != 16 || c.RQ["bits"] != float64(1) {
					t.Fatalf("named vectors = %+v, want an RQ-4 M=24 primary and an RQ-1 M=16 crop graph", schema.VectorConfig)
				}

				stored := f.snapshot(t)
				f.reset()
				publish()
				if f.batches != 0 || f.deleteCalls != 0 || f.vectorGets != 0 {
					t.Fatalf("replay: batches=%d deleteCalls=%d vectorGets=%d; want no write and no per-object read", f.batches, f.deleteCalls, f.vectorGets)
				}
				sameSnapshots(t, f.snapshot(t), stored)
			})
		}
	}
}

// cropTierEngine ranks nearVector searches over rows kept by tenant and
// named vector, by distance then segment id, and records each search.
type cropTierEngine struct {
	pb.WeaviateClient
	rows map[string][]cropTierRow // tenant + "/" + named vector

	mu       sync.Mutex
	searches []cropTierSearch
}

type cropTierRow struct {
	segment, version string
	distance         float32
}

type cropTierSearch struct {
	target       string
	regionFilter bool
}

func (e *cropTierEngine) Search(_ context.Context, req *pb.SearchRequest, _ ...grpc.CallOption) (*pb.SearchReply, error) {
	targets := req.GetNearVector().GetTargets().GetTargetVectors()
	if len(targets) != 1 || req.GetGroupBy() != nil || req.GetHybridSearch() != nil {
		return nil, fmt.Errorf("unexpected search %v", req)
	}
	e.mu.Lock()
	e.searches = append(e.searches, cropTierSearch{target: targets[0], regionFilter: strings.Contains(req.GetFilters().String(), regionLabelProperty)})
	e.mu.Unlock()
	rows := slices.Clone(e.rows[req.GetTenant()+"/"+targets[0]])
	slices.SortFunc(rows, func(a, b cropTierRow) int {
		if a.distance != b.distance {
			return int(a.distance*1e6) - int(b.distance*1e6)
		}
		return strings.Compare(a.segment, b.segment)
	})
	reply := &pb.SearchReply{}
	for _, row := range rows[:min(len(rows), int(req.GetLimit()))] {
		reply.Results = append(reply.Results, denseSearchResult(row.segment, row.version, row.distance))
	}
	return reply, nil
}

func (e *cropTierEngine) recorded() []cropTierSearch {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := slices.Clone(e.searches)
	slices.SortFunc(out, func(a, b cropTierSearch) int { return strings.Compare(a.target, b.target) })
	return slices.Compact(out)
}

// cropTierCorpus places 48 image segments, a quarter of them crops, with
// many distance ties across both graphs. Crops rank best overall, so a
// search that lost the crop graph or the primary one would differ.
func cropTierCorpus(g content.Generation) map[string][]cropTierRow {
	primary, crop := (&Store{}).VectorName(g, subtenantWireSpace), cropVectorName(g, subtenantWireSpace)
	if crop == "" {
		crop = primary
	}
	n := g.ShardCount()
	out := map[string][]cropTierRow{}
	for i := range 48 {
		version := fmt.Sprintf("crop-version-%02d", i/4)
		row := cropTierRow{segment: fmt.Sprintf("crop-segment-%02d", (i*29)%48), version: version, distance: float32(i%6) / 10}
		target := primary
		if i%4 == 3 {
			target, row.distance = crop, row.distance/2
		}
		tenant := tenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen)
		if n > 1 {
			tenant = shardTenantName(subtenantWireOrg, subtenantWireCorpus, subtenantWireGen, n, versionShard(version, n))
		}
		out[tenant+"/"+target] = append(out[tenant+"/"+target], row)
	}
	return out
}

func cropTierSearchRun(t *testing.T, g content.Generation, q retrieval.Request) ([]content.Candidate, []cropTierSearch) {
	t.Helper()
	engine := &cropTierEngine{rows: cropTierCorpus(g)}
	store := New("http://index.invalid")
	store.Client.Transport = &schemaCountingTransport{schema: `{"properties":[{"name":"displayPayload"}]}`}
	store.grpc = engine
	for _, name := range []string{store.VectorName(g, subtenantWireSpace), cropVectorName(g, subtenantWireSpace)} {
		store.vectors.Store(g.Collection+"/"+name, true)
	}
	q.Vector = []float32{1, 0, 0}
	got, err := store.Search(context.Background(), []retrieval.Route{subtenantWireRoute(g)}, corpus.Scope{Organization: subtenantWireOrg, Corpora: []string{subtenantWireCorpus}}, q)
	if err != nil {
		t.Fatal(err)
	}
	return got, engine.recorded()
}

// A crop-tier search ranks only the graphs its region selection can match.
// Selecting unlabelled segments ranks the primary graph with no region
// filter; selecting labels ranks the crop graph with it; anything else ranks
// both, and the merge equals one graph holding every vector, ties included,
// sharded or not, grouped by record or not.
func TestCropTierSearchSelectsAndMergesGraphs(t *testing.T) {
	tiered := cropTierGeneration(0, cropTierIndex())
	primary, crop := (&Store{}).VectorName(tiered, subtenantWireSpace), cropVectorName(tiered, subtenantWireSpace)
	for _, tc := range []struct {
		name             string
		include, exclude []string
		want             []cropTierSearch
	}{
		{"primary only", []string{""}, nil, []cropTierSearch{{target: primary}}},
		{"crops only", []string{cropTierLabel}, nil, []cropTierSearch{{target: crop, regionFilter: true}}},
		{"all images", nil, nil, []cropTierSearch{{target: crop}, {target: primary}}},
		{"excluded label", nil, []string{cropTierLabel}, []cropTierSearch{{target: crop, regionFilter: true}, {target: primary}}},
		{"primary and a label", []string{"", cropTierLabel}, nil, []cropTierSearch{{target: crop, regionFilter: true}, {target: primary}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, searches := cropTierSearchRun(t, tiered, retrieval.Request{Mode: "semantic", K: 10, RegionLabels: tc.include, ExcludeRegionLabels: tc.exclude})
			if !slices.Equal(searches, tc.want) {
				t.Fatalf("searches = %+v, want %+v", searches, tc.want)
			}
		})
	}

	// The legacy single graph keeps its region filter.
	legacy := cropTierGeneration(0, nil)
	_, searches := cropTierSearchRun(t, legacy, retrieval.Request{Mode: "semantic", K: 10, RegionLabels: []string{""}})
	if want := []cropTierSearch{{target: (&Store{}).VectorName(legacy, subtenantWireSpace), regionFilter: true}}; !slices.Equal(searches, want) {
		t.Fatalf("legacy searches = %+v, want %+v", searches, want)
	}

	for _, groupBy := range []string{"", "record"} {
		for _, k := range []int{1, 5, 12, 30, 48} {
			q := retrieval.Request{Mode: "semantic", K: k, GroupBy: groupBy}
			// A sharded single graph merges exactly as one tenant does.
			want, _ := cropTierSearchRun(t, cropTierGeneration(2, nil), q)
			if len(want) == 0 {
				t.Fatalf("K=%d group=%q: no baseline hits", k, groupBy)
			}
			for _, shardCount := range []int{0, 2, 4} {
				got, _ := cropTierSearchRun(t, cropTierGeneration(shardCount, cropTierIndex()), q)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("K=%d group=%q shards=%d:\n got %v\nwant %v", k, groupBy, shardCount, got, want)
				}
			}
		}
	}
}

// cropTierHybridSearch publishes the subtenant wire hybrid corpus to g, with
// the second passage of every document a labelled crop, and searches it.
// The ranker refuses Weaviate's native hybrid query, so every answer here is
// fused by the store.
func cropTierHybridSearch(t *testing.T, g content.Generation, q retrieval.Request) []content.Candidate {
	t.Helper()
	ctx := context.Background()
	ranker, docs := subtenantWireHybridCorpus(t, g, 6, 35)
	for i := range docs {
		docs[i].Segmentation.Segments[1].Derivation.Region = &content.ImageRegion{Width: 0.5, Height: 0.5, Label: cropTierLabel}
	}
	s, _ := subtenantWireRecordingStore(ranker.fakeWeaviate)
	if err := s.PublishDocuments(ctx, g, subtenantWireOrg, subtenantWireCorpus, docs); err != nil {
		t.Fatal(err)
	}
	s.grpc = ranker
	got, err := s.Search(ctx, []retrieval.Route{subtenantWireRoute(g)}, subtenantWireScope(), q)
	if err != nil {
		t.Fatalf("%d shards: %v", g.ShardCount(), err)
	}
	return got
}

// Item hybrid search over a crop tier reads the keyword leg once and the
// vector leg across both graphs, and fuses them once: the answer, scores
// and passages included, is the one graph's answer for either fusion,
// grouped by record or not, sharded or not.
func TestCropTierItemHybridFusesOnceAcrossGraphs(t *testing.T) {
	crops := 0
	for _, fusion := range []string{retrieval.FusionRelativeScore, retrieval.FusionRanked} {
		for _, groupBy := range []string{"", "record"} {
			for _, k := range []int{3, 6, 10} {
				name := fmt.Sprintf("%s/group=%q/K=%d", fusion, groupBy, k)
				q := retrieval.Request{Query: "beacon", Mode: "hybrid", K: k, GroupBy: groupBy, Vector: []float32{1, 0, 0},
					Hybrid: &retrieval.HybridOptions{Alpha: 0.6, Fusion: fusion}}
				want := cropTierHybridSearch(t, cropTierGeneration(0, nil), q)
				if len(want) != k {
					t.Fatalf("%s: one graph returned %d", name, len(want))
				}
				for _, c := range want {
					if strings.HasSuffix(c.SegmentID, "-passage-1") {
						crops++
					}
				}
				for _, shardCount := range []int{0, 4} {
					if got := cropTierHybridSearch(t, cropTierGeneration(shardCount, cropTierIndex()), q); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s shards=%d:\n got %v\nwant %v", name, shardCount, subtenantWireBrief(got), subtenantWireBrief(want))
					}
				}
			}
		}
	}
	if crops == 0 {
		t.Fatal("no answer ranked a crop, so the crop graph was never needed")
	}
}

// A hybrid search on the passage path over both graphs of a crop tier never
// sends Weaviate's own hybrid query, which would fuse within one graph: it
// fuses the keyword leg with the merged vector leg once, as the same corpus
// in one sharded graph does.
func TestCropTierLegacyHybridFusesOnceAcrossGraphs(t *testing.T) {
	legacy := func(shardCount int, crop *content.VectorIndex) content.Generation {
		g := cropTierGeneration(shardCount, crop)
		g.ItemKeywordsProjected = false
		return g
	}
	for _, fusion := range []string{retrieval.FusionRelativeScore, retrieval.FusionRanked} {
		for _, k := range []int{3, 10} {
			q := retrieval.Request{Query: "beacon", Mode: "hybrid", K: k, Vector: []float32{1, 0, 0},
				Hybrid: &retrieval.HybridOptions{Alpha: 0.6, Fusion: fusion}}
			// A sharded single graph fuses once, as one tenant would.
			want := cropTierHybridSearch(t, legacy(2, nil), q)
			if len(want) != k {
				t.Fatalf("%s K=%d: one graph returned %d", fusion, k, len(want))
			}
			for _, shardCount := range []int{0, 4} {
				if got := cropTierHybridSearch(t, legacy(shardCount, cropTierIndex()), q); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s K=%d shards=%d:\n got %v\nwant %v", fusion, k, shardCount, subtenantWireBrief(got), subtenantWireBrief(want))
				}
			}
		}
	}
}

// The crop vector takes its query controls and rescore limit from the
// deployment's crop setting, and its build settings and initial rescore
// limit from the generation. Once the deployment records no crop setting or
// another crop quantization, the graph keeps its live rescore limit.
func TestCropTierRuntimeSettings(t *testing.T) {
	ctx := context.Background()
	g := cropTierGeneration(0, &content.VectorIndex{Quantization: content.QuantizationRQ1, InitialRescoreLimit: 64, MaxConnections: 16})
	crop := cropVectorName(g, subtenantWireSpace)
	f := newFakeWeaviate()
	s, _, rest := ztAttachStore(f)
	var runtime *content.VectorIndex
	s.RuntimeIndex = func(string) content.VectorIndex {
		return content.VectorIndex{Quantization: content.QuantizationRQ4, Crop: runtime}
	}
	read := func() map[string]any {
		t.Helper()
		s.vectors = &sync.Map{} // as a new process
		if err := s.ensureVectors(ctx, g); err != nil {
			t.Fatal(err)
		}
		var schema struct {
			VectorConfig map[string]struct {
				VectorIndexConfig map[string]any `json:"vectorIndexConfig"`
			} `json:"vectorConfig"`
		}
		if err := json.Unmarshal(rest.schema.classes[g.Collection], &schema); err != nil {
			t.Fatal(err)
		}
		return schema.VectorConfig[crop].VectorIndexConfig
	}
	check := func(step string, config map[string]any, rescore float64, ef any) {
		t.Helper()
		rq, _ := config["rq"].(map[string]any)
		if config["maxConnections"] != float64(16) || rq["bits"] != float64(1) || rq["rescoreLimit"] != rescore || config["ef"] != ef {
			t.Fatalf("%s: crop vector config %v, want M=16, RQ-1, rescore %v and ef %v", step, config, rescore, ef)
		}
	}
	check("created without a deployment crop setting", read(), 64, nil)
	runtime = &content.VectorIndex{Quantization: content.QuantizationRQ1, RescoreLimit: 300, EF: 128}
	check("tuned", read(), 300, float64(128))
	runtime = &content.VectorIndex{Quantization: content.QuantizationRQ8, RescoreLimit: 20, EF: 96}
	check("deployment requantized", read(), 300, float64(96))
	runtime = nil
	check("deployment crop removed", read(), 300, nil)
}
