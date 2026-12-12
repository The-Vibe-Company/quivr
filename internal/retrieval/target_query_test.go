package retrieval_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/pluginhttp"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

const targetQueryManifest = `id: crossmodal.image
version: 1.0.0
compatibility:
  engine: ">=0.1.0 <0.3.0"
  plugin_api: "RANGE"
contributions:
  ingestion:
    spaces:
      crossmodal.image.vision:
        version: "1"
        model: crossmodal/vision-text-512
        dimensions: 2
        metric: cosine
        indexes: [image]
        query_modalities: [text]
`

// twoLegRanker asks for the same text in the same space twice in one round:
// once filtered on image segments, once unfiltered.
type twoLegRanker struct{ filteredVisualRanker }

func (r *twoLegRanker) Round(_ context.Context, q plugins.SearchRequest) ([]byte, error) {
	if q.Round == 1 {
		leg := func(filter map[string]any) map[string]any {
			req := map[string]any{"primitive": "near_vector", "space": "crossmodal.image.vision@1", "query_text": q.Query.Text, "k": q.Limit}
			if filter != nil {
				req["filter"] = filter
			}
			return req
		}
		return answer(map[string]any{"requests": []map[string]any{leg(nil), leg(map[string]any{"modalities": []string{"image"}})}})
	}
	return answer(map[string]any{"ranking": map[string]any{"hits": []map[string]any{{"segment_id": "img-seg-1", "score": 0.9}}}})
}

// A modality-filtered text leg asks the owner of its space for a query vector
// targeted at those modalities (Plugin API 0.24) only when the owner's
// plugin_api range admits only 0.24 or later, and the targeted vector never
// shares a query-vector cache entry with the same text's plain vector; an
// owner that cannot receive targets encodes the text once for both legs.
func TestModalityFilteredTextLegTargetsQueryEncoding(t *testing.T) {
	gen := content.Generation{
		ID: "gen-visual", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "crossmodal.image.vision@1",
		SourceNamespaceProjected: true, SpacesProjected: true, ModalityProjected: true,
		Spaces: []content.GenerationSpace{{ID: "crossmodal.image.vision@1", Role: content.SpaceServed, OwnerPluginID: "crossmodal.image"}},
	}
	ring, err := plugins.NewSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	signing, _ := json.Marshal(map[string]plugins.SigningKeys{"crossmodal.image": ring})
	t.Setenv(plugins.EnvSigningKeys, string(signing))
	for _, tc := range []struct {
		name, apiRange string
		uncached       bool
		want           []string // target_modalities of each embed_query, sorted
	}{
		{"0.24-only owner", ">=0.24.0 <0.25.0", false, []string{"", "image"}},
		{"owner admitting 0.23", ">=0.23.0 <0.25.0", false, []string{""}},
		{"owner admitting 0.23 without a cache", ">=0.23.0 <0.25.0", true, []string{"", "", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var received []string
			var pin *plugins.Pin
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v0/discovery" {
					_ = json.NewEncoder(w).Encode(map[string]any{"plugin_api": pin.PluginAPI(), "plugin": map[string]string{"id": pin.Manifest.ID, "version": pin.Manifest.Version}, "manifest_digest": pin.ManifestDigest, "contributions": pin.Manifest.Contributions.Names()})
					return
				}
				var req plugins.EmbedQueryRequest
				if r.URL.Path != plugins.EmbedQueryRoute || json.NewDecoder(r.Body).Decode(&req) != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				received = append(received, strings.Join(req.Query.TargetModalities, ","))
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"vector": []float64{0.6, 0.8}})
			}))
			t.Cleanup(server.Close)
			pin, err = plugins.LoadPinManifest([]byte(strings.Replace(targetQueryManifest, "RANGE", tc.apiRange, 1)), "vision", plugins.PinConfig{Endpoint: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			svc := retrieval.Service{
				Routing:      spaceRouting{"corpus": gen},
				Registry:     perCorpusSpaces{"corpus": {imageSpaceOnly(1)}},
				Spaces:       pluginhttp.Ingestor{Pin: pin},
				QueryVectors: retrieval.NewQueryVectorCache(),
				Projection: &spaceProjection{bySpace: map[string][]content.Candidate{
					"crossmodal.image.vision@1": {{SegmentID: "img-seg-1", GenerationID: gen.ID, Score: 0.9}},
				}},
				Ranker:   &twoLegRanker{},
				Hydrator: content.Hydrator{Baseline: multimodalBaseline{}, Blobs: fakeBlobs{}},
			}
			if tc.uncached {
				svc.QueryVectors = nil
			}
			// The second search reads both vectors from the cache.
			for range 2 {
				if _, err := svc.Search(context.Background(), searchScope, retrieval.Request{Query: "red beacon", CorpusIDs: []string{"corpus"}, Profile: "default", Mode: "hybrid", Limit: 5}); err != nil {
					t.Fatalf("Search: %v", err)
				}
			}
			slices.Sort(received)
			if !slices.Equal(received, tc.want) {
				t.Fatalf("embed_query target_modalities = %q, want %q (with a cache, each distinct vector is encoded once)", received, tc.want)
			}
		})
	}
}
