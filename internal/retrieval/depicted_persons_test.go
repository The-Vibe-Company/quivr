package retrieval_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// personsBaseline serves the rich fixture with stored common metadata as
// PostgreSQL jsonb prints it.
type personsBaseline struct {
	richBaseline
	meta json.RawMessage
}

func (b *personsBaseline) Hydrate(ctx context.Context, scope corpus.Scope, cs []content.Candidate) (map[int]content.Located, error) {
	out, err := b.richBaseline.Hydrate(ctx, scope, cs)
	for i, l := range out {
		l.Hydrated.CommonMetadata = b.meta
		out[i] = l
	}
	return out, err
}

// Plugin API 0.25 depicted persons reach only rankers whose range strictly
// speaks 0.25; older and wide ranges validate common metadata with
// additionalProperties false and get it without persons.
func TestCandidateCommonMetadataPersonsFollowPluginAPI(t *testing.T) {
	gen := content.Generation{ID: "gen-persons", Collection: "Shared", ProfileVersion: retrieval.ProfileVersion, SpaceID: "core.ingest.e5-small@1"}
	proj := &spaceProjection{bySpace: map[string][]content.Candidate{"": {{SegmentID: "seg-lead", GenerationID: gen.ID, Score: 0.9}}}}
	withPersons := json.RawMessage(`{"tags": ["harbour"], "persons": ["Jane Example", "John Sample"], "source_type": "image"}`)
	for _, tc := range []struct {
		name, apiRange string
		meta           json.RawMessage
		want           string
	}{
		{"0.25 range", ">=0.25.0 <0.26.0", withPersons, `{"tags":["harbour"],"persons":["Jane Example","John Sample"],"source_type":"image"}`},
		{"0.24 range", ">=0.24.0 <0.25.0", withPersons, `{"source_type":"image","tags":["harbour"]}`},
		{"wide range", ">=0.21.0 <0.26.0", withPersons, `{"source_type":"image","tags":["harbour"]}`},
		{"0.24 range persons only", ">=0.24.0 <0.25.0", json.RawMessage(`{"persons": ["Jane Example"]}`), ``},
		{"0.24 range without persons", ">=0.24.0 <0.25.0", json.RawMessage(`{"tags": ["harbour"]}`), `{"tags":["harbour"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranker := &richRanker{id: "example.persons", apiRange: tc.apiRange}
			svc := retrieval.Service{
				Routing:    spaceRouting{"corpus": gen},
				Projection: proj,
				Ranker:     ranker,
				Hydrator:   content.Hydrator{Baseline: &personsBaseline{meta: tc.meta}, Blobs: richBlobs{}},
			}
			if _, err := svc.Search(context.Background(), searchScope, retrieval.Request{Query: "harbour", CorpusIDs: []string{"corpus"}, Profile: "default", Mode: "lexical", Limit: 5}); err != nil {
				t.Fatalf("Search: %v", err)
			}
			if issues := plugins.ValidateDocument("retrieval-search-request.schema.json", ranker.rawServed); len(issues) > 0 {
				t.Fatalf("served round 2 request violates schema: %+v", issues)
			}
			if len(ranker.served) != 1 || len(ranker.served[0].Candidates) != 1 {
				t.Fatalf("served %+v, want one candidate", ranker.served)
			}
			got := ranker.served[0].Candidates[0].CommonMetadata
			if tc.want == "" {
				if len(got) != 0 {
					t.Fatalf("common_metadata = %s, want omitted", got)
				}
			} else if compact := compactJSON(t, got); compact != tc.want {
				t.Fatalf("common_metadata = %s, want %s", compact, tc.want)
			}
			if !strings.HasPrefix(tc.apiRange, ">=0.25") && strings.Contains(string(ranker.rawServed), "persons") {
				t.Fatalf("range %s received persons: %s", tc.apiRange, ranker.rawServed)
			}
		})
	}
}

func compactJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatal(err)
	}
	return b.String()
}
