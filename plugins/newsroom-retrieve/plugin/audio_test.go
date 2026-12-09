package plugin

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestSearchAudioModalityAcrossRerankerScoreSpaces(t *testing.T) {
	for _, tc := range []struct {
		name       string
		scope      []string
		modalities []string
		want       []string
		reranks    bool
	}{
		{"mixed with photos", nil, []string{"text", "audio", "image"}, []string{"T000", "T001", "T002"}, false},
		{"mixed transcripts and articles", nil, []string{"text", "audio"}, []string{"T001", "T000"}, true},
		{"audio only", []string{"audio"}, []string{"audio", "audio", "image", "text"}, []string{"T001", "T000"}, true},
		{"photo only", []string{"image"}, []string{"image", "image", "audio"}, []string{"T000", "T001"}, false},
		{"text only", []string{"text"}, []string{"text", "text", "audio", "image"}, []string{"T001", "T000"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, space := range []string{"logit", "probability"} {
				for _, scale := range []float64{1, 2} {
					t.Run(fmt.Sprintf("%s/scale=%g", space, scale), func(t *testing.T) {
						fake := newTEIWithScoreSpace(t, func(doc string, _ int) float64 {
							if strings.Contains(doc, "T001") {
								return 4 * scale
							}
							return -scale
						}, true)
						req := poolRequest(fake.srv.URL,
							fmt.Sprintf(`,"rerank_score_space":%q,"rerank_ranking":"zscore","rerank_weight":1,"rerank_top_k":10,"fallback_on_error":false,"visual_query_prefix":"photo of "`, space),
							strings.Repeat("x", len(tc.modalities)), tc.scope, 10)
						// EmbeddingGemma 2 indexes the transcript as text.
						req.Spaces[0].Indexes = []string{"text", "image"}
						for i, modality := range tc.modalities {
							c := &req.Served[0].Candidates[i]
							c.Modality = modality
							if modality == "audio" {
								// An upstream source label must never turn an explicit audio hit into a photo.
								c.CommonMetadata = &quivrplugin.CommonMetadata{SourceType: "photo"}
							}
						}
						r := retriever{client: fake.srv.Client()}
						req.Round = 1
						asked, err := r.Search(t.Context(), req)
						if err != nil || len(asked.Requests) != 1 {
							t.Fatalf("round 1 requests: %+v, %v", asked, err)
						}
						leg := asked.Requests[0]
						if slices.Equal(tc.scope, []string{"audio"}) {
							if leg.Primitive != quivrplugin.PrimitiveNearVector || leg.Space != req.Spaces[0].ID ||
								leg.Filter == nil || !slices.Equal(leg.Filter.Modalities, tc.scope) || leg.QueryText != req.Query.Text {
								t.Fatalf("audio must use the audio filter and the original text query, got %+v", leg)
							}
						}
						req.Round = 2
						req.Served[0].Request = leg
						got, err := r.Search(t.Context(), req)
						if err != nil {
							t.Fatal(err)
						}
						if ids := rankIDs(got); !slices.Equal(ids, tc.want) {
							t.Fatalf("ranked %v, want %v, hits %+v, calls %d", ids, tc.want, got.Ranking, fake.count())
						}
						if calls := fake.count(); (calls != 0) != tc.reranks {
							t.Fatalf("reranker calls = %d, expected active = %v", calls, tc.reranks)
						}
					})
				}
			}
		})
	}
}
