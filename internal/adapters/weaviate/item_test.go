package weaviate_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/weaviate"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/visibility"
)

// Real BM25 owns headline weighting, item frequency and query normalization.
func TestItemKeywordRanking(t *testing.T) {
	f := newAttachFixture(t)
	g := f.gen
	g.ItemKeywordsProjected = true
	g.MetadataProjected = true
	six, two := 6, 2
	g.Fields = []corpus.Field{
		{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}, Boost: &six},
		{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Boost: &two, Analyzer: "french_light"},
	}
	publish := func(id, title, body string, passages int) {
		seg := f.segmentation(id, body)
		seg.Segments = nil
		for i := 0; i < passages; i++ {
			seg.Segments = append(seg.Segments, content.Segment{ID: id + string(rune('a'+i)), PartKey: "body", Text: body})
		}
		v := content.Version{ID: seg.VersionID, RecordID: "record-" + id, Manifest: content.Manifest{Parts: []content.Part{
			{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: title}},
			{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: body}},
		}}}
		if err := f.store.Publish(f.ctx, g, f.org, f.corpusID, "feed", v, seg); err != nil {
			t.Fatal(err)
		}
	}
	publish("headline", "election", "Une nouvelle du port", 3)
	publish("body", "Une nouvelle du port", "election", 1)
	publish("accent", "Une nouvelle du port", "Les élections françaises et le thé", 3)
	q := retrieval.Request{Query: "election", Mode: "lexical", GroupBy: "record", K: 10}
	hits, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, q)
	if err != nil || len(hits) != 3 || hits[0].SegmentID != "headlinea" {
		t.Fatalf("boosted item hits: %+v %v", hits, err)
	}
	seen := map[string]bool{}
	for _, h := range hits {
		if seen[h.VersionID] {
			t.Fatalf("duplicate item: %+v", hits)
		}
		seen[h.VersionID] = true
	}
	q.Query = "the"
	hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, q)
	if err != nil || len(hits) != 1 || hits[0].SegmentID != "accenta" {
		t.Fatalf("French tea must survive English stopwords: %+v %v", hits, err)
	}
	// An English Corpus with the language-neutral analyzer folds accents but
	// never stems: French stemming would match "organisation" to "organ" and
	// highlight the earlier passage.
	english := f.gen
	english.ID = "english-generation"
	english.ItemKeywordsProjected = true
	english.Fields = []corpus.Field{{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Analyzer: "folded"}}
	publishEnglish := func(gen content.Generation, id, title string, passages ...string) {
		seg := f.segmentation(id, "")
		seg.Segments = nil
		for i, text := range passages {
			seg.Segments = append(seg.Segments, content.Segment{ID: id + string(rune('a'+i)), PartKey: "body", Text: text})
		}
		parts := []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: strings.Join(passages, "\n")}}}
		if title != "" {
			parts = append(parts, content.Part{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: title}})
		}
		v := content.Version{ID: seg.VersionID, RecordID: "record-" + id, Manifest: content.Manifest{Parts: parts}}
		if err := f.store.Publish(f.ctx, gen, f.org, gen.ID, "feed", v, seg); err != nil {
			t.Fatal(err)
		}
	}
	publishEnglish(english, "organ", "", "The organisation met", "An organ donor")
	publishEnglish(english, "society", "", "The organisation met")
	publishEnglish(english, "cafe", "", "Café opening")
	// With two analyzers, each copy is queried only with its own analysis:
	// French "nations" stems to the title's "nation", folded keeps the plural.
	mixed := english
	mixed.ID = "mixed-generation"
	mixed.Fields = append(english.Fields, corpus.Field{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}, Analyzer: "french_light"})
	publishEnglish(mixed, "nation", "", "Nation building")
	publishEnglish(mixed, "report", "Nation report", "Annual figures")
	for _, tc := range []struct {
		gen         content.Generation
		query, want string
	}{{english, "organ", "organb"}, {english, "cafe", "cafea"}, {mixed, "nations", "reporta"}} {
		hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: tc.gen.ID, Generation: tc.gen}}, corpus.Scope{Organization: f.org}, retrieval.Request{Query: tc.query, Mode: "lexical", GroupBy: "record", K: 10})
		if err != nil || len(hits) != 1 || hits[0].SegmentID != tc.want {
			t.Fatalf("%s %q: %+v %v, want only %s", tc.gen.ID, tc.query, hits, err, tc.want)
		}
	}
	q.Query = "election"
	q.GroupBy = ""
	hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, q)
	if err != nil || len(hits) != 7 {
		t.Fatalf("ungrouped passages: %+v %v", hits, err)
	}
	// A second Corpus has its own keyword recipe. Partition-local ranking
	// must not erase the first Corpus's headline boost during global fusion.
	other := g
	other.ID = "other-generation"
	one := 1
	other.Fields = []corpus.Field{{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Boost: &one}}
	seg := f.segmentation("cross-corpus", "election")
	v := content.Version{ID: seg.VersionID, RecordID: "other-record", Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "election"}}}}}
	if err := f.store.Publish(f.ctx, other, f.org, "other-corpus", "feed", v, seg); err != nil {
		t.Fatal(err)
	}
	q.GroupBy = "record"
	hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}, {CorpusID: "other-corpus", Generation: other}}, corpus.Scope{Organization: f.org}, q)
	if err != nil || len(hits) != 4 || hits[0].SegmentID != "headlinea" {
		t.Fatalf("cross-corpus boosted hits: %+v %v", hits, err)
	}
	vector := unitVector(11)
	var embeddings []content.EmbeddingData
	for _, id := range []string{"headlinea", "headlineb", "headlinec", "bodya", "accenta", "accentb", "accentc"} {
		embeddings = append(embeddings, f.embedding(g, id, vector))
	}
	if err := f.store.PublishEmbeddings(f.ctx, g, f.org, embeddings); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PublishEmbeddings(f.ctx, other, f.org, []content.EmbeddingData{f.embedding(other, "cross-corpus", vector)}); err != nil {
		t.Fatal(err)
	}
	q.Mode, q.Vector = "hybrid", vector
	hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}, {CorpusID: "other-corpus", Generation: other}}, corpus.Scope{Organization: f.org}, q)
	if err != nil || len(hits) != 4 || hits[0].SegmentID != "headlinea" {
		t.Fatalf("hybrid headline ranking after enrichment: %+v %v", hits, err)
	}
	// An upgrade can route both recipes. Their BM25 populations and hybrid
	// normalizations differ, so the page uses reciprocal ranks across recipes.
	legacy := f.gen
	legacy.ID = "legacy-generation"
	legacySeg := f.segmentation("legacy-hit", "election")
	legacyVersion := content.Version{ID: legacySeg.VersionID, Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "election"}}}}}
	if err := f.store.Publish(f.ctx, legacy, f.org, "legacy-corpus", "feed", legacyVersion, legacySeg); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PublishEmbeddings(f.ctx, legacy, f.org, []content.EmbeddingData{f.embedding(legacy, "legacy-hit", vector)}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"lexical", "hybrid"} {
		q.Mode, q.K = mode, 2
		hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}, {CorpusID: "legacy-corpus", Generation: legacy}}, corpus.Scope{Organization: f.org}, q)
		if err != nil || len(hits) != 2 {
			t.Fatalf("mixed %s hits: %+v %v", mode, hits, err)
		}
		seen := map[string]bool{}
		for _, hit := range hits {
			seen[hit.GenerationID] = true
			if hit.Score != 1.0/61 {
				t.Fatalf("mixed %s score scale: %+v", mode, hits)
			}
		}
		if !seen[g.ID] || !seen[legacy.ID] {
			t.Fatalf("mixed %s omitted a recipe's first-ranked item: %+v", mode, hits)
		}
	}
}

// Owns dense max aggregation and choosing the highest-scoring canonical passage.
func TestItemHybridKeepsBestPassage(t *testing.T) {
	f := newAttachFixture(t)
	g := f.gen
	g.ItemKeywordsProjected = true
	seg := f.segmentation("item", "harbour")
	seg.Segments = []content.Segment{{ID: "low", PartKey: "body", Text: "harbour"}, {ID: "other", PartKey: "body", Text: "harbour"}}
	for i := 0; i < 30; i++ {
		seg.Segments = append(seg.Segments, content.Segment{ID: fmt.Sprintf("filler-%02d", i), PartKey: "body", Text: "harbour"})
	}
	seg.Segments = append(seg.Segments, content.Segment{ID: "zz-best", PartKey: "body", Text: "harbour ferries"})
	seg.Segments = append(seg.Segments, content.Segment{ID: "zz-coverage", PartKey: "body", Text: "ferries boat water"})
	v := content.Version{ID: seg.VersionID, RecordID: "record", Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: strings.Repeat("harbour\n", 32) + "harbour ferries\nferries boat water"}}}}}
	if err := f.store.Publish(f.ctx, g, f.org, f.corpusID, "feed", v, seg); err != nil {
		t.Fatal(err)
	}
	query := unitVector(1)
	if err := f.store.PublishEmbeddings(f.ctx, g, f.org, []content.EmbeddingData{f.embedding(g, "low", unitVector(2)), f.embedding(g, "zz-best", query), f.embedding(g, "other", unitVector(3))}); err != nil {
		t.Fatal(err)
	}
	// The lexical scan budget counts canonical passages even after vectors
	// are attached: enriched physical copies must not occupy those slots.
	queryJSON, _ := json.Marshal(map[string]string{"query": fmt.Sprintf(`{Get{%s(where:{operator:And,operands:[{path:["organization"],operator:Equal,valueText:%q},{path:["generationId"],operator:Equal,valueText:%q},{path:["itemKind"],operator:Equal,valueText:"segment"}]},limit:100){segmentId}}}`, g.Collection, f.org, g.ID)})
	req, err := http.NewRequestWithContext(f.ctx, http.MethodPost, f.url+"/v1/graphql", strings.NewReader(string(queryJSON)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := f.store.Client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var scan struct {
		Data struct {
			Get map[string][]struct {
				SegmentID string `json:"segmentId"`
			} `json:"Get"`
		} `json:"data"`
		Errors []any `json:"errors"`
	}
	err = json.NewDecoder(res.Body).Decode(&scan)
	res.Body.Close()
	if err != nil || len(scan.Errors) != 0 || len(scan.Data.Get[g.Collection]) != len(seg.Segments) {
		t.Fatalf("lexical passage population after enrichment: %+v %v", scan, err)
	}
	for _, mode := range []string{"semantic", "hybrid"} {
		hits, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, retrieval.Request{Query: "harbour", Mode: mode, Vector: query, GroupBy: "record", K: 10})
		if err != nil || len(hits) != 1 || hits[0].SegmentID != "zz-best" {
			t.Fatalf("%s best passage %+v %v", mode, hits, err)
		}
	}
	if err := f.store.Publish(f.ctx, g, f.org, f.corpusID, "feed", v, seg); err != nil {
		t.Fatalf("replay after enrichment: %v", err)
	}
	hits, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, retrieval.Request{Query: "ferries", Mode: "lexical", GroupBy: "record", K: 1})
	if err != nil || len(hits) != 1 || hits[0].SegmentID != "zz-best" {
		t.Fatalf("lexical highlight %+v %v", hits, err)
	}
	// A partial match must still choose the best highlight within a bounded
	// dependency budget. Exhausting that budget fails immediately, without
	// sleeping or asserting machine-dependent latency.
	f.store.Client.Transport = &searchRequestBudget{next: f.store.Client.Transport, remaining: 4}
	hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, retrieval.Request{Query: "harbour harbour harbour ferries boat water", Mode: "lexical", GroupBy: "record", K: 1})
	if err != nil || len(hits) != 1 || hits[0].SegmentID != "zz-coverage" {
		t.Fatalf("distinct query-term highlight %+v %v", hits, err)
	}
}

func TestItemIndexedMetadataAndIdentityFilters(t *testing.T) {
	f := newAttachFixture(t)
	g := f.gen
	g.ItemKeywordsProjected = true
	g.MetadataProjected = true
	vector := unitVector(7)
	g.SpacesProjected = true
	g.Spaces = []content.GenerationSpace{{ID: g.SpaceID, Metric: "cosine"}}
	g.Fields = []corpus.Field{
		{Name: "heading", PartRole: "title", Type: "string", Roles: []string{"search", "filter"}},
		{Name: "categories", SourcePointer: "/provenance/categories", ValuePointer: "/label", Type: "string_array", Roles: []string{"filter"}},
	}
	for i := 0; i < 8; i++ {
		id := "outside" + string(rune('a'+i))
		date := "2026-01-01T00:00:00Z"
		namespace := "other"
		if i == 7 {
			id = "target"
			date = "2026-10-07T12:00:00Z"
			namespace = "feed"
		}
		seg := f.segmentation(id, "harbour")
		seg.Segments[0].Derivation.LexicalText = "harbour"
		v := content.Version{ID: seg.VersionID, RecordID: "record-" + id, Provenance: map[string]any{"categories": []any{map[string]any{"label": "science"}}}, Manifest: content.Manifest{Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "harbour"}}, {Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: "Harbour update"}}}}, Extensions: content.Extensions{"quivr.metadata": {SchemaVersion: "1", Data: map[string]any{"published_at": date, "language": "fr", "subjects": []any{"topic:science"}, "place": []any{"place:harbour"}}}}}
		if err := f.store.Publish(f.ctx, g, f.org, f.corpusID, namespace, v, seg); err != nil {
			t.Fatal(err)
		}
		if err := f.store.PublishEmbeddings(f.ctx, g, f.org, []content.EmbeddingData{f.embedding(g, id, vector)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"lexical", "semantic", "hybrid"} {
		q := retrieval.Request{Query: "harbour", Mode: mode, Vector: vector, GroupBy: "record", K: 2, RecordIDs: []string{"record-target"}, VersionIDs: []string{"version-target"}, SourceNamespaces: []string{"feed"}, Metadata: []corpus.MetadataFilter{{Field: "metadata.published_at", Gte: "2026-10-01T00:00:00Z", Lte: "2026-10-31T23:59:59Z"}, {Field: "metadata.language", AnyOf: []any{"fr"}}, {Field: "metadata.subjects", AnyOf: []any{"topic:science"}}, {Field: "metadata.place", AnyOf: []any{"place:harbour"}}}}
		q.Metadata = append(q.Metadata, corpus.MetadataFilter{Field: "heading", AnyOf: []any{"Harbour update"}}, corpus.MetadataFilter{Field: "categories", AnyOf: []any{"science"}})
		hits, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, q)
		if err != nil || len(hits) != 1 || hits[0].SegmentID != "target" {
			t.Fatalf("%s filters %+v %v", mode, hits, err)
		}
		q.RecordIDs = []string{"record-outsidea"}
		hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, q)
		if err != nil || len(hits) != 0 {
			t.Fatalf("%s mismatched identity %+v %v", mode, hits, err)
		}
		if mode == "lexical" {
			q.Field, q.RecordIDs = retrieval.FieldLexical, []string{"record-target"}
			hits, err = f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, q)
			if err != nil || len(hits) == 0 {
				t.Fatalf("plugin lexical identity filter: %+v %v", hits, err)
			}
			for _, h := range hits {
				if h.SegmentID != "target" {
					t.Fatalf("plugin lexical identity leaked: %+v", hits)
				}
			}
		}
	}
	// Range indexing is a schema contract, not a timing assertion.
	res, err := f.store.Client.Get(f.url + "/v1/schema/" + g.Collection)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var schema struct {
		Properties []struct {
			DataType   []string `json:"dataType"`
			Range      bool     `json:"indexRangeFilters"`
			Searchable bool     `json:"indexSearchable"`
			Filterable bool     `json:"indexFilterable"`
		} `json:"properties"`
	}
	if err := json.NewDecoder(res.Body).Decode(&schema); err != nil {
		t.Fatal(err)
	}
	dates := 0
	for _, p := range schema.Properties {
		if len(p.DataType) > 0 && p.DataType[0] == "date" {
			dates++
			if !p.Range || !p.Filterable || p.Searchable {
				t.Fatalf("date index flags: %+v", p)
			}
		}
	}
	if dates == 0 {
		t.Fatal("publication date index missing")
	}
	// Shared keyword anchors stay ownerless. Higher-scoring anchors from
	// another owner must not consume an evaluation owner's candidate window.
	for _, owner := range []string{"served.owner", "trial.owner"} {
		body, title := "other", "ownerterm"
		if owner == "trial.owner" {
			body, title = "ownerterm", "other"
		}
		seg := f.segmentation(owner, body)
		seg.Recipe = "plugin:" + owner + "@1.0.0"
		v := content.Version{ID: seg.VersionID, RecordID: "record-" + owner, Manifest: content.Manifest{Parts: []content.Part{{Key: "title", Role: "title", Content: content.Text{Kind: "text", Text: title}}, {Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: body}}}}}
		if err := f.store.Publish(f.ctx, g, f.org, f.corpusID, "owner-feed", v, seg); err != nil {
			t.Fatal(err)
		}
	}
	for _, mode := range []string{"lexical", "hybrid"} {
		q := retrieval.Request{Query: "ownerterm", Mode: mode, Vector: vector, K: 1, GroupBy: "record", SourceNamespaces: []string{"owner-feed"}, EvaluationPlugin: "trial.owner", Hybrid: &retrieval.HybridOptions{Alpha: 0, Fusion: retrieval.FusionRelativeScore}}
		hits, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}, corpus.Scope{Organization: f.org}, q)
		if err != nil || len(hits) != 1 || hits[0].SegmentID != "trial.owner" {
			t.Fatalf("%s owner-eligible item refill: %+v %v", mode, hits, err)
		}
	}
}

// Enforce the search's dependency budget while leaving real Weaviate ranking,
// filtering and passage selection in the owner test.
type searchRequestBudget struct {
	next      http.RoundTripper
	remaining int
}

func (b *searchRequestBudget) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/v1/graphql" {
		b.remaining--
		if b.remaining < 0 {
			return nil, errors.New("search dependency request budget exhausted")
		}
	}
	return b.next.RoundTrip(r)
}

// Owns bounded recovery when individually valid passages exceed the text
// response budget. Every passage belongs to the same item, so text is needed.
func TestItemPassageResponseBudget(t *testing.T) {
	text := strings.Repeat("harbour ", 1<<17)
	rows := func(count int, withText bool) []itemSearchRow {
		out := make([]itemSearchRow, count)
		for i := range out {
			out[i] = itemSearchRow{Segment: fmt.Sprintf("passage-%03d", i), Version: "version"}
			if withText {
				out[i].Text = text
				if i == 0 {
					out[i].Text = strings.Repeat("other ", 1<<17)
				}
			}
		}
		return out
	}
	textReads := 0
	transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
		switch {
		case strings.Contains(query, "bm25:"):
			return itemSearchResponse([]itemSearchRow{{Version: "version", Score: "1"}}), nil
		case !strings.Contains(query, "passageText"):
			return itemSearchResponse(rows(17, false)), nil
		default:
			textReads++
			if textReads > 1 {
				return nil, errors.New("recovery needs only the metadata already read")
			}
			return itemSearchResponse(rows(17, true)), nil
		}
	})
	hits, err := runItemSearch(t.Context(), transport, retrieval.Request{Query: "harbour", Mode: "lexical", GroupBy: "record", K: 10})
	if err != nil || len(hits) != 1 || hits[0].SegmentID != "passage-000" || textReads != 1 {
		t.Fatalf("large-passage search: %+v, %v, %d text reads", hits, err, textReads)
	}
}

func TestItemSearchOverlapsQueriesWithinRequestDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		var mu sync.Mutex
		started := map[string]bool{}
		allStarted := make(chan struct{})
		transport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
			var leg string
			switch {
			case strings.Contains(query, "nearVector:"):
				leg = "dense"
			case strings.Contains(query, "_folded^"):
				leg = "analyzed"
			case strings.Contains(query, "bm25:"):
				leg = "raw"
			default:
				return itemSearchResponse(nil), nil
			}
			mu.Lock()
			started[leg] = true
			if len(started) == 3 {
				close(allStarted)
			}
			mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-allStarted:
			}
			// Advance the virtual clock past the shared client's 4 s timeout.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
			}
			if leg == "dense" {
				distance := 0.1
				return itemSearchResponse([]itemSearchRow{{Segment: "best", Version: "version", Distance: &distance}}), nil
			}
			return itemSearchResponse(nil), nil
		})
		store := weaviate.New("http://index.invalid")
		store.Client.Transport = transport
		g := content.Generation{
			ID: "generation", Collection: "ItemSearch", ItemKeywordsProjected: true,
			Fields: []corpus.Field{
				{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}},
				{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Analyzer: "folded"},
			},
		}
		hits, err := store.Search(ctx, []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{Query: "harbour", Mode: "hybrid", Vector: []float32{1}, GroupBy: "record", K: 3})
		if err != nil || len(hits) != 1 || hits[0].SegmentID != "best" {
			t.Fatalf("hybrid search with a slow index: %+v, %v (started %v)", hits, err, started)
		}
	})
}

func matchesFieldFilter(query, field, value string) bool {
	quoted := strconv.Quote(value)
	if strings.Contains(query, `{path:[`+strconv.Quote(field)+`],operator:Equal,valueText:`+quoted) {
		return true
	}
	prefix := `{path:[` + strconv.Quote(field) + `],operator:ContainsAny,valueText:[`
	for rest := query; ; {
		idx := strings.Index(rest, prefix)
		if idx < 0 {
			return false
		}
		rest = rest[idx+len(prefix):]
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return false
		}
		if strings.Contains(rest[:end], quoted) {
			return true
		}
		rest = rest[end+1:]
	}
}

func TestItemSearchFetchesTextOnlyForPassageSelection(t *testing.T) {
	for _, mode := range []struct {
		group, fusion string
		wantText      []string
		wantHits      map[string]bool
	}{
		{"", retrieval.FusionRelativeScore, nil, map[string]bool{"a-dense": true, "b-dense": true, "a-sparse": true, "b-sparse": true, "single": true}},
		{"record", retrieval.FusionRelativeScore, []string{"a-sparse", "b-sparse"}, map[string]bool{"b-dense": true, "b-sparse": true, "single": true}},
		{"record", retrieval.FusionRanked, []string{"a-dense", "b-dense", "a-sparse", "b-sparse"}, map[string]bool{"b-dense": true, "b-sparse": true, "single": true}},
	} {
		t.Run(mode.group+"/"+mode.fusion, func(t *testing.T) {
			textReads := 0
			passages := []itemSearchRow{
				{Segment: "a-dense", Version: "dense", Text: "harbour boat"},
				{Segment: "a-sparse", Version: "sparse", Text: "harbour"},
				{Segment: "b-dense", Version: "dense", Text: "harbour"},
				{Segment: "b-sparse", Version: "sparse", Text: "harbour boat"},
				{Segment: "single", Version: "single", Text: "other"},
			}
			transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
				switch {
				case strings.Contains(query, "nearVector:"):
					distance := 0.1
					return itemSearchResponse([]itemSearchRow{{Segment: "b-dense", Version: "dense", Distance: &distance}}), nil
				case strings.Contains(query, "bm25:"):
					return itemSearchResponse([]itemSearchRow{{Version: "dense", Score: "2"}, {Version: "sparse", Score: "2"}, {Version: "single", Score: "1"}}), nil
				case strings.Contains(query, "passageText"):
					textReads++
					var rows []itemSearchRow
					for _, row := range passages {
						if matchesFieldFilter(query, "segmentId", row.Segment) {
							rows = append(rows, row)
						}
					}
					if len(rows) != len(mode.wantText) {
						return nil, fmt.Errorf("projected text for %v, want %v", rows, mode.wantText)
					}
					for _, id := range mode.wantText {
						if !matchesFieldFilter(query, "segmentId", id) {
							return nil, fmt.Errorf("missing text for %s", id)
						}
					}
					return itemSearchResponse(rows), nil
				default:
					rows := append([]itemSearchRow(nil), passages...)
					for i := range rows {
						rows[i].Text = ""
					}
					return itemSearchResponse(rows), nil
				}
			})
			hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
				Query: "harbour boat", Mode: "hybrid", Vector: []float32{1}, GroupBy: mode.group, K: 10,
				Hybrid: &retrieval.HybridOptions{Alpha: 0.5, Fusion: mode.fusion},
			})
			wantReads := 0
			if len(mode.wantText) > 0 {
				wantReads = 1
			}
			if err != nil || len(hits) != len(mode.wantHits) || textReads != wantReads {
				t.Fatalf("item search: %+v, %v, %d text reads (want %d)", hits, err, textReads, wantReads)
			}
			for _, hit := range hits {
				if !mode.wantHits[hit.SegmentID] {
					t.Fatalf("unexpected passage %s in %+v", hit.SegmentID, hits)
				}
			}
		})
	}
}

func TestItemPassageSelectionPrefersSubstantiveAndBM25(t *testing.T) {
	richHarbour := "Maritime authorities published a detailed schedule for the harbour ferries operating across the northern bay throughout the autumn season."
	richHarbourDense := "Harbour planners confirmed that harbour ferries will double harbour departures because ferries now carry record commuter traffic daily."
	richCommon := "The quarterly report summarizes municipal spending across regional schools, transit corridors, libraries, and water treatment plants."
	richRare := "Engineers deployed new photovoltaic arrays across coastal stations to stabilize afternoon electricity supply during peak summer demand."
	richLead := "Delegates met in Geneva on Monday to negotiate binding targets for grid modernization, industrial efficiency, and cross-border energy storage."
	richFrench := "Les élections municipales ont mobilisé une forte participation dans les communes côtières autour des transports publics et du logement."
	richFrenchStop := "Le conseil municipal a présenté le plan annuel des investissements pour le réseau fluvial et les équipements scolaires régionaux."

	for _, tc := range []struct {
		name     string
		analyzer string
		query    string
		passages []itemSearchRow
		want     string
	}{
		{
			name:     "rich paragraph beats 8-char matching boilerplate",
			analyzer: "folded",
			query:    "harbour",
			passages: []itemSearchRow{
				{Segment: "aaa-boilerplate", Version: "v1", Text: "Harbour."},
				{Segment: "zzz-rich", Version: "v1", Text: richHarbour},
			},
			want: "zzz-rich",
		},
		{
			name:     "rich paragraph beats short multi-term dateline boilerplate",
			analyzer: "folded",
			query:    "harbour 2026",
			passages: []itemSearchRow{
				{Segment: "aaa-dateline", Version: "v1", Text: "Harbour 2026"},
				{Segment: "zzz-rich", Version: "v1", Text: richHarbour},
			},
			want: "zzz-rich",
		},
		{
			name:     "title match with zero body hits prefers rich paragraph over 8-char footer",
			analyzer: "folded",
			query:    "unmatched-title-token",
			passages: []itemSearchRow{
				{Segment: "aaa-footer", Version: "v1", Text: "Page 1/4"},
				{Segment: "bbb-notice", Version: "v1", Text: "All rights reserved by the publisher for this edition."},
				{Segment: "zzz-lead", Version: "v1", Text: richLead},
			},
			want: "zzz-lead",
		},
		{
			name:     "bm25 breaks equal coverage ties by term frequency",
			analyzer: "folded",
			query:    "harbour ferries",
			passages: []itemSearchRow{
				{Segment: "aaa-single", Version: "v1", Text: richHarbour},
				{Segment: "zzz-multi", Version: "v1", Text: richHarbourDense},
			},
			want: "zzz-multi",
		},
		{
			name:     "bm25 breaks equal coverage ties by rare query term idf",
			analyzer: "folded",
			query:    "photovoltaic report",
			passages: []itemSearchRow{
				{Segment: "aaa-common-1", Version: "v1", Text: richCommon},
				{Segment: "bbb-common-2", Version: "v1", Text: richCommon + " Additional budget appendices follow."},
				{Segment: "ccc-common-3", Version: "v1", Text: richCommon + " Committee minutes are archived online."},
				{Segment: "zzz-rare", Version: "v1", Text: richRare},
			},
			want: "zzz-rare",
		},
		{
			name:     "french analyzer prefers rich paragraph over 8-char boilerplate",
			analyzer: "french_light",
			query:    "election",
			passages: []itemSearchRow{
				{Segment: "aaa-short", Version: "v1", Text: "Élection"},
				{Segment: "zzz-rich", Version: "v1", Text: richFrench},
			},
			want: "zzz-rich",
		},
		{
			name:     "stopword-only query under french analyzer falls back to folded scoring",
			analyzer: "french_light",
			query:    "le",
			passages: []itemSearchRow{
				{Segment: "aaa-short", Version: "v1", Text: "Le 2026."},
				{Segment: "zzz-rich", Version: "v1", Text: richFrenchStop},
			},
			want: "zzz-rich",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
				switch {
				case strings.Contains(query, "bm25:"):
					return itemSearchResponse([]itemSearchRow{{Version: "v1", Score: "4.2"}}), nil
				case strings.Contains(query, "passageText"):
					return itemSearchResponse(tc.passages), nil
				default:
					meta := append([]itemSearchRow(nil), tc.passages...)
					for i := range meta {
						meta[i].Text = ""
					}
					return itemSearchResponse(meta), nil
				}
			})
			store := weaviate.New("http://index.invalid")
			store.Client.Transport = transport
			g := content.Generation{
				ID: "generation", Collection: "ItemSearch", ItemKeywordsProjected: true,
				Fields: []corpus.Field{{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Analyzer: tc.analyzer}},
			}
			hits, err := store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{
				Query: tc.query, Mode: "lexical", GroupBy: "record", K: 10,
			})
			if err != nil || len(hits) != 1 || hits[0].SegmentID != tc.want {
				t.Fatalf("got %+v, err=%v; want segment %s", hits, err, tc.want)
			}
		})
	}
}

func TestItemSearchBoundsPassageScansToTopK(t *testing.T) {
	const totalItems = 60
	rich := "Maritime authorities published a detailed schedule for the harbour ferries operating across the northern bay throughout the autumn season."
	bm25Rows := make([]itemSearchRow, totalItems)
	byVersion := make(map[string][]itemSearchRow, totalItems)
	for i := 0; i < totalItems; i++ {
		ver := fmt.Sprintf("v-%03d", i)
		bm25Rows[i] = itemSearchRow{Version: ver, Score: fmt.Sprintf("%.2f", float64(totalItems-i))}
		byVersion[ver] = []itemSearchRow{
			{Segment: fmt.Sprintf("aaa-%03d", i), Version: ver, Text: "Harbour."},
			{Segment: fmt.Sprintf("zzz-%03d", i), Version: ver, Text: rich},
		}
	}

	parseLimit := func(query string) int {
		idx := strings.LastIndex(query, "limit:")
		if idx < 0 {
			return -1
		}
		rest := query[idx+len("limit:"):]
		end := strings.IndexAny(rest, "), }")
		if end > 0 {
			rest = rest[:end]
		}
		n, _ := strconv.Atoi(rest)
		return n
	}

	filterPassages := func(query string, withText bool) []itemSearchRow {
		var out []itemSearchRow
		for i := 0; i < totalItems; i++ {
			ver := fmt.Sprintf("v-%03d", i)
			for _, row := range byVersion[ver] {
				if matchesFieldFilter(query, "segmentId", row.Segment) ||
					matchesFieldFilter(query, "versionId", ver) {
					if !withText {
						row.Text = ""
					}
					out = append(out, row)
				}
			}
		}
		return out
	}

	t.Run("hybrid bounds scan limits, skips tail scan when top-K covered, and reuses dense tail passages", func(t *testing.T) {
		var mu sync.Mutex
		var textVersions []string
		var tailQueried bool
		denseTailVer := "v-040"
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			lim := parseLimit(query)
			if lim >= 2400 {
				return nil, fmt.Errorf("unexpected 2400-passage scan limit %d in %s", lim, query)
			}
			switch {
			case strings.Contains(query, "nearVector:"):
				if lim > 600 {
					return nil, fmt.Errorf("dense scan limit %d exceeds 600", lim)
				}
				d := 0.1
				return itemSearchResponse([]itemSearchRow{{Segment: "dense-40", Version: denseTailVer, Distance: &d}}), nil
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse(bm25Rows), nil
			case strings.Contains(query, "passageText"):
				rows := filterPassages(query, true)
				mu.Lock()
				for _, r := range rows {
					textVersions = append(textVersions, r.Version)
				}
				mu.Unlock()
				return itemSearchResponse(rows), nil
			default:
				if lim > 512 {
					return nil, fmt.Errorf("passage metadata scan limit %d exceeds 512", lim)
				}
				if strings.Contains(query, strconv.Quote("v-039")) || strings.Contains(query, strconv.Quote(denseTailVer)) {
					mu.Lock()
					tailQueried = true
					mu.Unlock()
				}
				return itemSearchResponse(filterPassages(query, false)), nil
			}
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "hybrid", Vector: []float32{1}, GroupBy: "record", Limit: 5, K: retrieval.CandidateLimit,
			Hybrid: &retrieval.HybridOptions{Alpha: 0.5, Fusion: retrieval.FusionRelativeScore},
		})
		if err != nil {
			t.Fatalf("hybrid search failed: %v", err)
		}
		// Limit 5 gives selectK = 10 (5 + min(5, 10)); all 10 top items are covered so
		// fetchTail is skipped while dense tail item v-040 is reused from denseMap.
		if len(hits) != 11 {
			t.Fatalf("got %d hits, want 10 top-K items + 1 dense tail item", len(hits))
		}
		if tailQueried {
			t.Fatal("tail passage query should be skipped when topCovered >= selectK")
		}
		// Limit 5 gives selectionK = 10 (5 + min(5, 10)), so only v-000..v-009 get text scoring.
		seenText := map[string]bool{}
		for _, v := range textVersions {
			seenText[v] = true
			if v >= "v-010" {
				t.Fatalf("fetched passageText for tail version %s outside top-K", v)
			}
		}
		if len(seenText) != 10 {
			t.Fatalf("fetched passageText for %d versions, want 10 top-K versions", len(seenText))
		}
		byVer := map[string]string{}
		for _, h := range hits {
			byVer[h.VersionID] = h.SegmentID
		}
		for i := 0; i < 10; i++ {
			ver := fmt.Sprintf("v-%03d", i)
			if want := fmt.Sprintf("zzz-%03d", i); byVer[ver] != want {
				t.Fatalf("top-K version %s picked %s, want rich passage %s", ver, byVer[ver], want)
			}
		}
		if byVer[denseTailVer] != "dense-40" {
			t.Fatalf("dense tail version %s picked %s, want dense-40", denseTailVer, byVer[denseTailVer])
		}
	})

	t.Run("owner-filtered top items promote eligible tail items into text selection", func(t *testing.T) {
		var textVersions []string
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			switch {
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse(bm25Rows[:15]), nil
			case strings.Contains(query, "passageText"):
				rows := filterPassages(query, true)
				for _, r := range rows {
					textVersions = append(textVersions, r.Version)
				}
				return itemSearchResponse(rows), nil
			default:
				// Only v-010..v-014 belong to the requested owner; v-000..v-009 return empty.
				var out []itemSearchRow
				for _, r := range filterPassages(query, false) {
					if r.Version >= "v-010" {
						out = append(out, r)
					}
				}
				return itemSearchResponse(out), nil
			}
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", Limit: 2, K: 15, EvaluationPlugin: "trial.owner",
		})
		if err != nil {
			t.Fatalf("owner-filtered lexical search failed: %v", err)
		}
		if len(hits) != 5 {
			t.Fatalf("got %d hits, want 5 owner-eligible items", len(hits))
		}
		// Limit 2 gives selectionK = 4; top 4 eligible promoted items (v-010..v-013) pick rich passages.
		byVer := map[string]string{}
		for _, h := range hits {
			byVer[h.VersionID] = h.SegmentID
		}
		for i := 10; i < 14; i++ {
			ver := fmt.Sprintf("v-%03d", i)
			if want := fmt.Sprintf("zzz-%03d", i); byVer[ver] != want {
				t.Fatalf("promoted version %s picked %s, want rich passage %s", ver, byVer[ver], want)
			}
		}
		for _, v := range textVersions {
			if v == "v-014" {
				t.Fatal("should not fetch passageText beyond promoted selectionK")
			}
		}
	})

	t.Run("max limit retains hydration headroom for text-based passage selection", func(t *testing.T) {
		const maxLimitItems = 70
		rows := make([]itemSearchRow, maxLimitItems)
		passages := make(map[string][]itemSearchRow, maxLimitItems)
		for i := 0; i < maxLimitItems; i++ {
			ver := fmt.Sprintf("m-%03d", i)
			rows[i] = itemSearchRow{Version: ver, Score: fmt.Sprintf("%.2f", float64(maxLimitItems-i))}
			passages[ver] = []itemSearchRow{
				{Segment: fmt.Sprintf("aaa-%03d", i), Version: ver, Text: "Harbour."},
				{Segment: fmt.Sprintf("zzz-%03d", i), Version: ver, Text: rich},
			}
		}
		var mu sync.Mutex
		textVers := map[string]bool{}
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			lim := parseLimit(query)
			if lim >= 2400 {
				return nil, fmt.Errorf("unexpected 2400-passage scan limit %d", lim)
			}
			switch {
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse(rows), nil
			case strings.Contains(query, "passageText"):
				var out []itemSearchRow
				for i := 0; i < maxLimitItems; i++ {
					ver := fmt.Sprintf("m-%03d", i)
					for _, row := range passages[ver] {
						if matchesFieldFilter(query, "segmentId", row.Segment) {
							out = append(out, row)
							mu.Lock()
							textVers[ver] = true
							mu.Unlock()
						}
					}
				}
				return itemSearchResponse(out), nil
			default:
				var out []itemSearchRow
				for i := 0; i < maxLimitItems; i++ {
					ver := fmt.Sprintf("m-%03d", i)
					if !matchesFieldFilter(query, "versionId", ver) {
						continue
					}
					for _, row := range passages[ver] {
						row.Text = ""
						out = append(out, row)
					}
				}
				if lim > 0 && len(out) > lim {
					out = out[:lim]
				}
				return itemSearchResponse(out), nil
			}
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", Limit: retrieval.MaxLimit, K: retrieval.CandidateLimit,
		})
		wantSelected := retrieval.MaxLimit + 10
		if err != nil || len(hits) != wantSelected {
			t.Fatalf("max-limit search: len=%d, want %d, err=%v", len(hits), wantSelected, err)
		}
		if len(textVers) != wantSelected {
			t.Fatalf("fetched passageText for %d versions, want %d (MaxLimit + 10 headroom)", len(textVers), wantSelected)
		}
		byVer := map[string]string{}
		for _, h := range hits {
			byVer[h.VersionID] = h.SegmentID
		}
		for i := 0; i < wantSelected; i++ {
			ver := fmt.Sprintf("m-%03d", i)
			if want := fmt.Sprintf("zzz-%03d", i); byVer[ver] != want {
				t.Fatalf("version %s picked %s, want rich passage %s", ver, byVer[ver], want)
			}
		}
		for i := wantSelected; i < maxLimitItems; i++ {
			ver := fmt.Sprintf("m-%03d", i)
			if textVers[ver] {
				t.Fatalf("unexpected passageText fetch for tail version %s", ver)
			}
		}
	})

	t.Run("high-passage item saturating top or tail scan cap cannot starve other ranked versions", func(t *testing.T) {
		var allPassages []itemSearchRow
		// v-huge has 600 early-sorting passages ("aaa-0000".."aaa-0599"), enough
		// to fill the entire 512-row shared scan window before later segmentIds appear.
		for i := 0; i < 600; i++ {
			allPassages = append(allPassages, itemSearchRow{Segment: fmt.Sprintf("aaa-%04d", i), Version: "v-huge", Text: "Harbour."})
		}
		allPassages = append(allPassages,
			itemSearchRow{Segment: "zzz-top-short", Version: "v-top-starved", Text: "Harbour."},
			itemSearchRow{Segment: "zzz-top-rich", Version: "v-top-starved", Text: rich},
		)
		for i := 0; i < 600; i++ {
			allPassages = append(allPassages, itemSearchRow{Segment: fmt.Sprintf("aab-%04d", i), Version: "v-tail-huge", Text: "Harbour."})
		}
		allPassages = append(allPassages, itemSearchRow{Segment: "zzz-tail-only", Version: "v-tail-starved", Text: rich})

		// Sort all passages by segmentId asc, matching Weaviate's passageOrder.
		bm25 := []itemSearchRow{
			{Version: "v-top-starved", Score: "10.0"},
			{Version: "v-huge", Score: "9.0"},
			{Version: "v-tail-huge", Score: "5.0"},
			{Version: "v-tail-starved", Score: "4.0"},
		}
		var mu sync.Mutex
		textVers := map[string]bool{}
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			lim := parseLimit(query)
			if lim >= 2400 {
				return nil, fmt.Errorf("unexpected 2400-passage scan limit %d", lim)
			}
			switch {
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse(bm25), nil
			case strings.Contains(query, "passageText"):
				var out []itemSearchRow
				for _, row := range allPassages {
					if matchesFieldFilter(query, "segmentId", row.Segment) {
						out = append(out, row)
						mu.Lock()
						textVers[row.Version] = true
						mu.Unlock()
					}
				}
				return itemSearchResponse(out), nil
			default:
				var out []itemSearchRow
				for _, row := range allPassages {
					if matchesFieldFilter(query, "versionId", row.Version) {
						row.Text = ""
						out = append(out, row)
					}
				}
				if lim > 0 && len(out) > lim {
					out = out[:lim]
				}
				return itemSearchResponse(out), nil
			}
		})
		// Limit 1 gives selectionK = 2, so v-top-starved and v-huge are in top.
		// Both are covered (recovering v-top-starved from the saturated 512-row scan),
		// so fetchTail is skipped cleanly.
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", Limit: 1, K: retrieval.CandidateLimit,
		})
		if err != nil {
			t.Fatalf("starvation test failed: %v", err)
		}
		if len(hits) != 2 {
			t.Fatalf("got %d hits (%+v), want 2 top-K versions when topCovered >= selectK", len(hits), hits)
		}
		if hits[0].VersionID != "v-top-starved" || hits[0].SegmentID != "zzz-top-rich" {
			t.Fatalf("top-ranked starved version got %+v, want v-top-starved/zzz-top-rich", hits[0])
		}
		if textVers["v-tail-starved"] || textVers["v-tail-huge"] {
			t.Fatalf("tail versions must not fetch passageText: %v", textVers)
		}

		// When topCovered < selectK (e.g. a top item has no passages for the owner),
		// fetchTail runs and recovers v-tail-starved even when v-tail-huge saturates the tail cap.
		bm25WithMissingTop := []itemSearchRow{
			{Version: "v-top-missing", Score: "11.0"},
			{Version: "v-huge", Score: "9.0"},
			{Version: "v-tail-huge", Score: "5.0"},
			{Version: "v-tail-starved", Score: "4.0"},
		}
		tailRecoveryTransport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
			if strings.Contains(query, "bm25:") {
				return itemSearchResponse(bm25WithMissingTop), nil
			}
			return transport(ctx, query)
		})
		recoveredTailHits, err := runItemSearch(t.Context(), tailRecoveryTransport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", Limit: 1, K: retrieval.CandidateLimit,
		})
		if err != nil {
			t.Fatalf("tail starvation recovery failed: %v", err)
		}
		if len(recoveredTailHits) != 3 {
			t.Fatalf("got %d hits (%+v), want 3 versions including recovered v-tail-starved", len(recoveredTailHits), recoveredTailHits)
		}
		if recoveredTailHits[2].VersionID != "v-tail-starved" || recoveredTailHits[2].SegmentID != "zzz-tail-only" {
			t.Fatalf("tail starved version got %+v, want v-tail-starved/zzz-tail-only", recoveredTailHits[2])
		}

		// Ungrouped mode (GroupBy == "") must also recover starved top-ranked versions
		// when a high-passage item fills the 512-row shared scan window.
		ungroupedHits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "", Limit: 2, K: retrieval.CandidateLimit,
		})
		if err != nil {
			t.Fatalf("ungrouped starvation test failed: %v", err)
		}
		foundStarved := false
		for _, h := range ungroupedHits {
			if h.VersionID == "v-top-starved" {
				foundStarved = true
				break
			}
		}
		if !foundStarved {
			t.Fatalf("ungrouped search starved v-top-starved; got %d hits", len(ungroupedHits))
		}
	})

	t.Run("dense grouped refill caps scan depth below 2400", func(t *testing.T) {
		var maxSeen int
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			lim := parseLimit(query)
			if lim > maxSeen {
				maxSeen = lim
			}
			// Always return `lim` passages belonging to a single version to force refill.
			d := 0.2
			rows := make([]itemSearchRow, lim)
			for i := range rows {
				rows[i] = itemSearchRow{Segment: fmt.Sprintf("seg-%04d", i), Version: "only-version", Distance: &d}
			}
			return itemSearchResponse(rows), nil
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "semantic", Vector: []float32{1}, GroupBy: "record", K: retrieval.CandidateLimit,
		})
		if err != nil || len(hits) != 1 {
			t.Fatalf("dense refill: %+v, %v", hits, err)
		}
		if maxSeen != 600 {
			t.Fatalf("dense max scan depth = %d, want 600", maxSeen)
		}
	})
}

type itemSearchRow struct {
	Segment  string
	Version  string
	Text     string
	Score    string
	Distance *float64
}

func itemSearchResponse(rows []itemSearchRow) []byte {
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		value := map[string]any{"segmentId": row.Segment, "generationId": "generation", "versionId": row.Version}
		if row.Segment != "" {
			// Every segment row is a unified segment, as Weaviate reports it
			// to the version-pinned passage scans that read the kind.
			value["itemKind"] = "segment"
		}
		if row.Text != "" {
			value["passageText"] = row.Text
		}
		if row.Score != "" || row.Distance != nil {
			value["_additional"] = map[string]any{"score": row.Score, "distance": row.Distance}
		}
		out = append(out, value)
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]any{"Get": map[string]any{"ItemSearch": out}}})
	return body
}

type itemSearchTransport func(context.Context, string) ([]byte, error)

func (h itemSearchTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body := []byte(`{}`)
	if r.URL.Path == "/v1/graphql" {
		var req struct{ Query string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		var err error
		body, err = h(r.Context(), req.Query)
		if err != nil {
			return nil, err
		}
	} else if !strings.HasPrefix(r.URL.Path, "/v1/schema/") {
		return nil, errors.New("unexpected projection endpoint")
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
}

func runItemSearch(ctx context.Context, transport http.RoundTripper, q retrieval.Request) ([]content.Candidate, error) {
	store := weaviate.New("http://index.invalid")
	store.Client.Transport = transport
	g := content.Generation{
		ID: "generation", Collection: "ItemSearch", ItemKeywordsProjected: true,
		Fields: []corpus.Field{{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Analyzer: "folded"}},
	}
	return store.Search(ctx, []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, q)
}

func TestItemSearchAndReplayWithLegacyAndUnifiedSegments(t *testing.T) {
	f := newAttachFixture(t)
	// This test observes search immediately before the REST seed deletion.
	f.store = weaviate.New(f.url, f.apiKey)
	t.Cleanup(f.store.Close)
	g := f.gen
	g.ItemKeywordsProjected, g.SpacesProjected = true, true
	f.store.LegacySpace = g.SpaceID
	routes := []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}
	scope := corpus.Scope{Organization: f.org}
	vector := unitVector(1)
	for _, name := range []string{"legacy", "unified"} {
		seg := f.segmentation(name, "harbour ferry")
		seg.Segments[0].Derivation.LexicalText = name + " harbour ferry"
		v := content.Version{ID: seg.VersionID, RecordID: name, Manifest: content.Manifest{
			Parts: []content.Part{{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: "harbour ferry"}}},
		}}
		publish := func() error { return f.store.Publish(f.ctx, g, f.org, f.corpusID, "feed", v, seg) }
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		anchor := lexicalObject(f.objects(g, name))
		if name == "legacy" {
			// Restore the 2.x seed layout before attachment. It must keep
			// the same UUID and its separate enriched object on replay.
			path := f.url + "/v1/objects/" + g.Collection + "/" + anchor.ID
			req, err := http.NewRequestWithContext(f.ctx, http.MethodPatch, path,
				strings.NewReader(`{"properties":{"itemKind":"passage"}}`))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			res, err := f.store.Client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusNoContent {
				t.Fatalf("restore legacy passage: %s", res.Status)
			}
		}
		transport := f.store.Client.Transport
		var checkedSwap bool
		if name == "unified" {
			f.store.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodDelete && req.URL.Path == "/v1/batch/objects" {
					// Just before the seed is retired, both immutable
					// snapshots must be visible to plugin lexical search.
					objects := f.objects(g, name)
					if plain, enriched := shape(objects); plain != 1 || enriched != 1 {
						t.Errorf("segment swap visibility: %+v", objects)
					}
					hits, err := f.store.Search(f.ctx, routes, scope, retrieval.Request{
						Query: name, Mode: "lexical", Field: retrieval.FieldLexical, RecordIDs: []string{name}, K: 3,
					})
					if err != nil || len(hits) == 0 || hits[0].SegmentID != name {
						t.Errorf("plugin lexical during segment swap: %+v, %v", hits, err)
					}
					checkedSwap = true
				}
				return transport.RoundTrip(req)
			})
		}
		data := []content.EmbeddingData{f.embedding(g, name, vector)}
		for _, write := range []func() error{
			func() error { return f.store.PublishEmbeddings(f.ctx, g, f.org, data) },
			publish,
			func() error { return f.store.PublishEmbeddings(f.ctx, g, f.org, data) },
		} {
			if err := write(); err != nil {
				t.Fatal(err)
			}
		}
		f.store.Client.Transport = transport
		objects := f.objects(g, name)
		if name == "legacy" {
			if lexical, enriched := shape(objects); lexical != 1 || enriched != 1 || lexicalObject(objects).ID != anchor.ID {
				t.Fatalf("legacy segment after replay: %+v", objects)
			}
		} else if !checkedSwap || len(objects) != 1 || objects[0].ID == anchor.ID || !objects[0].Vector {
			t.Fatalf("unified segment after replay: %+v", objects)
		}
	}
	for _, mode := range []string{"lexical", "semantic", "hybrid"} {
		hits, err := f.store.Search(f.ctx, routes, scope, retrieval.Request{
			Query: "harbour", Vector: vector, Mode: mode, GroupBy: "record", K: 2,
		})
		if err != nil || len(hits) != 2 || hits[0].SegmentID == hits[1].SegmentID {
			t.Fatalf("mixed %s search: %+v, %v", mode, hits, err)
		}
	}
}

// Deep candidate pools (k > 100, up to 400 in Plugin API 0.21) scale scan
// ceilings cleanly without saturating at 512/600.
func TestItemSearchScalesScanCapsForDeepCandidatePools(t *testing.T) {
	parseLim := func(query string) int {
		idx := strings.LastIndex(query, "limit:")
		if idx < 0 {
			return -1
		}
		rest := query[idx+len("limit:"):]
		if end := strings.IndexAny(rest, "), }"); end > 0 {
			rest = rest[:end]
		}
		n, _ := strconv.Atoi(rest)
		return n
	}

	t.Run("grouped dense search refills past 600 when k > 100", func(t *testing.T) {
		var seenDenseLimits []int
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			lim := parseLim(query)
			seenDenseLimits = append(seenDenseLimits, lim)
			// Return lim rows belonging to only 100 versions on the initial 2*limit wave
			// (1200) so grouped dense search must refill to 2400 to reach limit=600 unique versions.
			rows := make([]itemSearchRow, lim)
			d := 0.1
			for i := range rows {
				ver := fmt.Sprintf("v-%04d", i%100)
				if lim > 1200 {
					ver = fmt.Sprintf("v-%04d", i%600)
				}
				rows[i] = itemSearchRow{Segment: fmt.Sprintf("seg-%04d", i), Version: ver, Distance: &d}
			}
			return itemSearchResponse(rows), nil
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "semantic", Vector: []float32{1}, GroupBy: "record", Limit: 200, K: 600,
		})
		if err != nil {
			t.Fatalf("deep dense search failed: %v", err)
		}
		if len(hits) != 600 {
			t.Fatalf("got %d hits, want 600", len(hits))
		}
		if len(seenDenseLimits) < 2 || seenDenseLimits[0] != 1200 || seenDenseLimits[1] != 2400 {
			t.Fatalf("dense scan limits = %v, want initial 2x + refill [1200 2400]", seenDenseLimits)
		}
	})

	t.Run("grouped sparse tail scan scales past 512 for 400-candidate pools", func(t *testing.T) {
		const totalItems = 400
		bm25Rows := make([]itemSearchRow, totalItems)
		passages := make([]itemSearchRow, totalItems)
		for i := range totalItems {
			ver := fmt.Sprintf("v-%04d", i)
			bm25Rows[i] = itemSearchRow{Version: ver, Score: fmt.Sprintf("%.2f", float64(totalItems-i))}
			passages[i] = itemSearchRow{Segment: fmt.Sprintf("seg-%04d", i), Version: ver}
		}
		var maxPassageLimit int
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			lim := parseLim(query)
			if strings.Contains(query, "bm25:") {
				return itemSearchResponse(bm25Rows), nil
			}
			if lim > maxPassageLimit {
				maxPassageLimit = lim
			}
			var out []itemSearchRow
			for _, row := range passages {
				if matchesFieldFilter(query, "versionId", row.Version) {
					out = append(out, row)
				}
			}
			return itemSearchResponse(out), nil
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", Limit: 200, K: 400,
		})
		if err != nil {
			t.Fatalf("deep sparse search failed: %v", err)
		}
		if len(hits) != totalItems {
			t.Fatalf("got %d hits, want %d", len(hits), totalItems)
		}
		if maxPassageLimit <= 512 {
			t.Fatalf("max passage scan limit = %d, want > 512 for 400-item tail", maxPassageLimit)
		}
	})
}

// Regression test for BM25F stopword masking: analyzed fields (e.g. french_light)
// must not also run on the unfiltered raw branch where stopwords inflate raw BM25
// and mask stemmed matches; an all-stopword query falls back to raw fields.
func TestItemBM25AnalyzedFieldsSkipRawStopwordMasking(t *testing.T) {
	t.Run("french_light fields query only analyzed stems and never raw stopwords", func(t *testing.T) {
		var mu sync.Mutex
		var bm25Queries []string
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			if strings.Contains(query, "bm25:") {
				mu.Lock()
				bm25Queries = append(bm25Queries, query)
				mu.Unlock()
				if strings.Contains(query, "_fr^") {
					return itemSearchResponse([]itemSearchRow{
						{Version: "stemmed-match", Score: "3.0"},
						{Version: "stopword-heavy", Score: "1.0"},
					}), nil
				}
				// Simulate raw stopword masking: if a raw branch were issued,
				// stopword-heavy would outscore the stemmed match.
				return itemSearchResponse([]itemSearchRow{
					{Version: "stopword-heavy", Score: "9.5"},
				}), nil
			}
			return itemSearchResponse([]itemSearchRow{
				{Segment: "seg-stemmed", Version: "stemmed-match"},
				{Segment: "seg-stopword", Version: "stopword-heavy"},
			}), nil
		})
		store := weaviate.New("http://index.invalid")
		store.Client.Transport = transport
		six, two := 6, 2
		g := content.Generation{
			ID: "generation", Collection: "ItemSearch", ItemKeywordsProjected: true,
			Fields: []corpus.Field{
				{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}, Boost: &six, Analyzer: "french_light"},
				{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Boost: &two, Analyzer: "french_light"},
				{Name: "caption", PartRole: "caption", Type: "string", Roles: []string{"search"}, Analyzer: "french_light"},
				{Name: "transcript", PartRole: "transcript", Type: "string", Roles: []string{"search"}, Analyzer: "french_light"},
			},
		}
		hits, err := store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{
			Query: "les élections de la ville", Mode: "lexical", GroupBy: "record", K: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(bm25Queries) != 1 {
			t.Fatalf("issued %d BM25 branches (%v), want exactly 1 analyzed french_light branch", len(bm25Queries), bm25Queries)
		}
		if !strings.Contains(bm25Queries[0], `_fr^6`) || !strings.Contains(bm25Queries[0], `_fr^2`) || strings.Contains(bm25Queries[0], `"les `) {
			t.Fatalf("unexpected BM25 query: %s", bm25Queries[0])
		}
		if len(hits) != 2 || hits[0].SegmentID != "seg-stemmed" {
			t.Fatalf("hits = %+v, want stemmed-match ranked first without raw stopword masking", hits)
		}

		// All-stopword query falls back to raw fields so BM25 still answers.
		bm25Queries = nil
		_, err = store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{
			Query: "le de la", Mode: "lexical", GroupBy: "record", K: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(bm25Queries) != 1 || strings.Contains(bm25Queries[0], "_fr^") || !strings.Contains(bm25Queries[0], `query:"le de la"`) || !strings.Contains(bm25Queries[0], "^6") {
			t.Fatalf("all-stopword fallback BM25 queries = %v, want 1 raw fallback branch including analyzed fields", bm25Queries)
		}
	})

	t.Run("mixed schema keeps raw branch restricted to non-analyzed fields", func(t *testing.T) {
		var mu sync.Mutex
		var bm25Queries []string
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			if strings.Contains(query, "bm25:") {
				mu.Lock()
				bm25Queries = append(bm25Queries, query)
				mu.Unlock()
			}
			return itemSearchResponse(nil), nil
		})
		store := weaviate.New("http://index.invalid")
		store.Client.Transport = transport
		six, two := 6, 2
		g := content.Generation{
			ID: "generation", Collection: "ItemSearch", ItemKeywordsProjected: true,
			Fields: []corpus.Field{
				{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}, Boost: &six},
				{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Boost: &two, Analyzer: "french_light"},
			},
		}
		if _, err := store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{
			Query: "les élections de la ville", Mode: "lexical", GroupBy: "record", K: 10,
		}); err != nil {
			t.Fatal(err)
		}
		if len(bm25Queries) != 2 {
			t.Fatalf("issued %d BM25 branches, want 2 (1 raw for unanalyzed fields, 1 french_light for body)", len(bm25Queries))
		}
		var sawRawWithoutBody, sawAnalyzedBodyOnly bool
		for _, q := range bm25Queries {
			if strings.Contains(q, "_fr^2") && !strings.Contains(q, "^6") {
				sawAnalyzedBodyOnly = true
			}
			if strings.Contains(q, "^6") && !strings.Contains(q, "^2") {
				sawRawWithoutBody = true
			}
		}
		if !sawRawWithoutBody || !sawAnalyzedBodyOnly {
			t.Fatalf("mixed schema BM25 branches = %v, want raw without body (^6, no ^2) and analyzed body-only (_fr^2)", bm25Queries)
		}

		// All-stopword query also falls back the analyzed body field onto the raw branch.
		bm25Queries = nil
		if _, err := store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{
			Query: "le de la", Mode: "lexical", GroupBy: "record", K: 10,
		}); err != nil {
			t.Fatal(err)
		}
		if len(bm25Queries) != 1 || !strings.Contains(bm25Queries[0], "^6") || !strings.Contains(bm25Queries[0], "^2") {
			t.Fatalf("mixed schema all-stopword BM25 branches = %v, want 1 raw branch including both title (^6) and body (^2)", bm25Queries)
		}
	})
}

func TestContainsAnyFiltersAndLegacyCallerDeadline(t *testing.T) {
	t.Run("version, passage, and source namespace filters use ContainsAny", func(t *testing.T) {
		var mu sync.Mutex
		var queries []string
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			mu.Lock()
			queries = append(queries, query)
			mu.Unlock()
			switch {
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse([]itemSearchRow{
					{Version: "v1", Score: "2"},
					{Version: "v2", Score: "1"},
				}), nil
			case strings.Contains(query, "passageText"):
				return itemSearchResponse([]itemSearchRow{
					{Segment: "s1", Version: "v1", Text: "harbour ferries"},
					{Segment: "s2", Version: "v1", Text: "harbour"},
				}), nil
			default:
				return itemSearchResponse([]itemSearchRow{
					{Segment: "s1", Version: "v1"},
					{Segment: "s2", Version: "v1"},
					{Segment: "s3", Version: "v2"},
				}), nil
			}
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query:            "harbour",
			Mode:             "lexical",
			GroupBy:          "record",
			K:                10,
			SourceNamespaces: []string{"ns-a", "ns-b"},
		})
		if err != nil || len(hits) != 2 {
			t.Fatalf("item search = %+v, %v", hits, err)
		}
		var sawSourceContainsAny, sawVersionContainsAny, sawSegmentContainsAny bool
		for _, q := range queries {
			if strings.Contains(q, `{path:["sourceNamespace"],operator:ContainsAny,valueText:["ns-a","ns-b"]}`) {
				sawSourceContainsAny = true
			}
			if strings.Contains(q, `{path:["versionId"],operator:ContainsAny,valueText:[`) {
				sawVersionContainsAny = true
			}
			if strings.Contains(q, `{path:["segmentId"],operator:ContainsAny,valueText:["s1","s2"]}`) {
				sawSegmentContainsAny = true
			}
		}
		if !sawSourceContainsAny || !sawVersionContainsAny || !sawSegmentContainsAny {
			t.Fatalf("expected ContainsAny for sourceNamespace=%t versionId=%t segmentId=%t; queries=%v",
				sawSourceContainsAny, sawVersionContainsAny, sawSegmentContainsAny, queries)
		}
	})

	t.Run("legacy search propagates caller deadline past default client timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var seenQuery string
			transport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
				seenQuery = query
				// Advance the virtual clock past the shared client's 4 s timeout.
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(5 * time.Second):
				}
				return itemSearchResponse([]itemSearchRow{{Segment: "legacy-seg", Score: "1.5"}}), nil
			})
			store := weaviate.New("http://index.invalid")
			store.Client.Transport = transport
			g := content.Generation{ID: "generation", Collection: "ItemSearch"}
			hits, err := store.Search(ctx, []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{
				Query: "harbour", Mode: "lexical", K: 5, SourceNamespaces: []string{"ns-a", "ns-b"},
			})
			if err != nil || len(hits) != 1 || hits[0].SegmentID != "legacy-seg" {
				t.Fatalf("legacy search with caller deadline: %+v, %v", hits, err)
			}
			if !strings.Contains(seenQuery, `{path:["sourceNamespace"],operator:ContainsAny,valueText:["ns-a","ns-b"]}`) {
				t.Fatalf("legacy search did not use ContainsAny for sourceNamespace: %s", seenQuery)
			}
		})
	})
}

type panicVisibilityResolver struct {
	siblingStarted  chan struct{}
	siblingCanceled chan struct{}
	once            sync.Once
}

func (p *panicVisibilityResolver) Sources(ctx context.Context, _, corpusID string, _ []string) (visibility.Sources, error) {
	if corpusID == "panic-corpus" {
		<-p.siblingStarted
		panic("injected visibility panic")
	}
	p.once.Do(func() { close(p.siblingStarted) })
	<-ctx.Done()
	close(p.siblingCanceled)
	return visibility.Sources{}, ctx.Err()
}

func (p *panicVisibilityResolver) Current(context.Context, string, map[string]int64) (bool, error) {
	return true, nil
}

func (p *panicVisibilityResolver) SourceVersions(context.Context, string, string, []string, int) ([]string, error) {
	return nil, nil
}

func TestItemSearchErrgroupPanicRecovery(t *testing.T) {
	t.Run("dense leg panic returns ErrUnavailable and cancels sparse sibling", func(t *testing.T) {
		sparseStarted := make(chan struct{})
		sparseCanceled := make(chan struct{})
		transport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
			if strings.Contains(query, "nearVector:") {
				<-sparseStarted
				panic("injected dense panic")
			}
			close(sparseStarted)
			<-ctx.Done()
			close(sparseCanceled)
			return nil, ctx.Err()
		})
		_, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "hybrid", Vector: []float32{1}, GroupBy: "record", K: 10,
		})
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("err = %v, want retrieval.ErrUnavailable", err)
		}
		<-sparseCanceled
	})

	t.Run("sparse BM25 leg panic returns ErrUnavailable and cancels sibling BM25 leg", func(t *testing.T) {
		siblingStarted := make(chan struct{})
		siblingCanceled := make(chan struct{})
		transport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
			if strings.Contains(query, "_folded^") {
				<-siblingStarted
				panic("injected bm25 panic")
			}
			close(siblingStarted)
			<-ctx.Done()
			close(siblingCanceled)
			return nil, ctx.Err()
		})
		store := weaviate.New("http://index.invalid")
		store.Client.Transport = transport
		g := content.Generation{
			ID: "generation", Collection: "ItemSearch", ItemKeywordsProjected: true,
			Fields: []corpus.Field{
				{Name: "title", PartRole: "title", Type: "string", Roles: []string{"search"}},
				{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}, Analyzer: "folded"},
			},
		}
		_, err := store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", K: 10,
		})
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("err = %v, want retrieval.ErrUnavailable", err)
		}
		<-siblingCanceled
	})

	t.Run("concurrent ambiguous text/tail leg panic returns ErrUnavailable and cancels sibling", func(t *testing.T) {
		tailStarted := make(chan struct{})
		tailCanceled := make(chan struct{})
		// Limit 70 exceeds selectK (60) so topCovered == 60 still launches the
		// concurrent resolveAmbiguousPassages + fetchTail errgroup.
		bm25 := make([]itemSearchRow, 61)
		topRows := make([]itemSearchRow, 0, 61)
		for i := range 61 {
			ver := fmt.Sprintf("v-%03d", i)
			bm25[i] = itemSearchRow{Version: ver, Score: fmt.Sprintf("%d", 100-i)}
			if i < 60 {
				topRows = append(topRows, itemSearchRow{Segment: fmt.Sprintf("s-%03d-a", i), Version: ver})
			}
		}
		topRows = append(topRows, itemSearchRow{Segment: "s-000-b", Version: "v-000"})
		transport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
			switch {
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse(bm25), nil
			case strings.Contains(query, "passageText"):
				<-tailStarted
				panic("injected ambiguous text panic")
			case matchesFieldFilter(query, "versionId", "v-060"):
				close(tailStarted)
				<-ctx.Done()
				close(tailCanceled)
				return nil, ctx.Err()
			default:
				return itemSearchResponse(topRows), nil
			}
		})
		_, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", Limit: 70, K: 70,
		})
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("err = %v, want retrieval.ErrUnavailable", err)
		}
		<-tailCanceled
	})

	t.Run("recoverMissingPassages panic returns ErrUnavailable and cancels sibling recovery", func(t *testing.T) {
		siblingStarted := make(chan struct{})
		siblingCanceled := make(chan struct{})
		bm25 := []itemSearchRow{
			{Version: "v-huge", Score: "3"},
			{Version: "v-miss-1", Score: "2"},
			{Version: "v-miss-2", Score: "1"},
		}
		hugePassages := make([]itemSearchRow, 256)
		for i := range hugePassages {
			hugePassages[i] = itemSearchRow{Segment: fmt.Sprintf("aaa-%04d", i), Version: "v-huge"}
		}
		transport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
			switch {
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse(bm25), nil
			case strings.Contains(query, `{path:["versionId"],operator:Equal,valueText:"v-miss-1"}`):
				<-siblingStarted
				panic("injected recovery panic")
			case strings.Contains(query, `{path:["versionId"],operator:Equal,valueText:"v-miss-2"}`):
				close(siblingStarted)
				<-ctx.Done()
				close(siblingCanceled)
				return nil, ctx.Err()
			default:
				return itemSearchResponse(hugePassages), nil
			}
		})
		_, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour", Mode: "lexical", GroupBy: "record", Limit: 5, K: 10,
		})
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("err = %v, want retrieval.ErrUnavailable", err)
		}
		<-siblingCanceled
	})

	t.Run("multi-route searchRouted panic returns ErrUnavailable and cancels sibling route", func(t *testing.T) {
		siblingStarted := make(chan struct{})
		siblingCanceled := make(chan struct{})
		var mu sync.Mutex
		firstTenant := ""
		transport := itemSearchTransport(func(ctx context.Context, query string) ([]byte, error) {
			mu.Lock()
			isFirst := firstTenant == ""
			if isFirst {
				firstTenant = query
				mu.Unlock()
				close(siblingStarted)
				<-ctx.Done()
				close(siblingCanceled)
				return nil, ctx.Err()
			}
			mu.Unlock()
			<-siblingStarted
			panic("injected route search panic")
		})
		store := weaviate.New("http://index.invalid")
		store.Client.Transport = transport
		g1 := content.Generation{ID: "gen-1", Collection: weaviate.InitialCollection}
		g2 := content.Generation{ID: "gen-2", Collection: weaviate.InitialCollection}
		routes := []retrieval.Route{{CorpusID: "c1", Generation: g1}, {CorpusID: "c2", Generation: g2}}
		_, err := store.Search(t.Context(), routes, corpus.Scope{Organization: "org"}, retrieval.Request{
			Query: "harbour", Mode: "lexical", K: 5,
		})
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("err = %v, want retrieval.ErrUnavailable", err)
		}
		<-siblingCanceled
	})

	t.Run("resolveVisibility panic returns ErrUnavailable and cancels sibling route", func(t *testing.T) {
		resolver := &panicVisibilityResolver{
			siblingStarted:  make(chan struct{}),
			siblingCanceled: make(chan struct{}),
		}
		store := weaviate.New("http://index.invalid")
		store.Visibility = resolver
		g := content.Generation{ID: "gen", Collection: weaviate.InitialCollection}
		routes := []retrieval.Route{
			{CorpusID: "wait-corpus", Generation: g},
			{CorpusID: "panic-corpus", Generation: g},
		}
		ctx := visibility.WithPrincipals(t.Context(), []string{"group:reader"})
		_, err := store.Search(ctx, routes, corpus.Scope{Organization: "org", Corpora: []string{"wait-corpus", "panic-corpus"}}, retrieval.Request{
			Query: "harbour", Mode: "lexical", K: 5,
		})
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("err = %v, want retrieval.ErrUnavailable", err)
		}
		<-resolver.siblingCanceled
	})

	t.Run("single-route resolveVisibility panic returns ErrUnavailable", func(t *testing.T) {
		siblingStarted := make(chan struct{})
		close(siblingStarted)
		resolver := &panicVisibilityResolver{
			siblingStarted:  siblingStarted,
			siblingCanceled: make(chan struct{}),
		}
		store := weaviate.New("http://index.invalid")
		store.Visibility = resolver
		g := content.Generation{ID: "gen", Collection: weaviate.InitialCollection}
		routes := []retrieval.Route{{CorpusID: "panic-corpus", Generation: g}}
		ctx := visibility.WithPrincipals(t.Context(), []string{"group:reader"})
		_, err := store.Search(ctx, routes, corpus.Scope{Organization: "org", Corpora: []string{"panic-corpus"}}, retrieval.Request{
			Query: "harbour", Mode: "lexical", K: 5,
		})
		if !errors.Is(err, retrieval.ErrUnavailable) {
			t.Fatalf("err = %v, want retrieval.ErrUnavailable", err)
		}
	})
}

// TestJSONStreamRFC8259ParityWithEncodingJSON verifies that the streaming HTTP
// GraphQL decoder in item.go matches encoding/json on RFC-8259 surrogate
// resync, null field semantics, and strict JSON number validation across both
// full-buffer and 1-byte chunked reads.
func TestJSONStreamRFC8259ParityWithEncodingJSON(t *testing.T) {
	type refRow struct {
		SegmentID    string `json:"segmentId"`
		GenerationID string `json:"generationId"`
		VersionID    string `json:"versionId"`
		Text         string `json:"passageText"`
		Additional   struct {
			Score    *string  `json:"score"`
			Distance *float64 `json:"distance"`
		} `json:"_additional"`
	}
	decodeWithStdJSON := func(raw string, dense bool) ([]content.Candidate, error) {
		var out struct {
			Data   struct{ Get map[string][]refRow } `json:"data"`
			Errors []any                             `json:"errors"`
		}
		if err := json.NewDecoder(strings.NewReader(raw)).Decode(&out); err != nil {
			return nil, err
		}
		if len(out.Errors) > 0 {
			return nil, errors.New("graphql errors")
		}
		rows, ok := out.Data.Get["ItemSearch"]
		if !ok {
			return nil, errors.New("missing collection")
		}
		candidates := make([]content.Candidate, 0, len(rows))
		for _, r := range rows {
			score := 0.0
			if dense {
				if r.Additional.Distance != nil {
					score = 1 - *r.Additional.Distance
				} else if r.Additional.Score != nil {
					score, _ = strconv.ParseFloat(*r.Additional.Score, 64)
				}
			} else if r.Additional.Score != nil {
				score, _ = strconv.ParseFloat(*r.Additional.Score, 64)
			}
			candidates = append(candidates, content.Candidate{
				SegmentID:    r.SegmentID,
				GenerationID: r.GenerationID,
				VersionID:    r.VersionID,
				Score:        score,
			})
		}
		return candidates, nil
	}

	runStreaming := func(raw string, dense, oneByte bool) ([]content.Candidate, error) {
		store := weaviate.New("http://index.invalid")
		store.Client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body io.Reader = strings.NewReader(raw)
			if oneByte {
				body = iotest.OneByteReader(body)
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(body),
				Request:    r,
			}, nil
		})
		g := content.Generation{ID: "generation", Collection: "ItemSearch"}
		req := retrieval.Request{Query: "harbour", Mode: "lexical", K: 10}
		if dense {
			req = retrieval.Request{Mode: "semantic", Vector: []float32{1}, K: 10}
		}
		return store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "organization"}, req)
	}

	wrap := func(rowsJSON string) string {
		return `{"data":{"Get":{"ItemSearch":[` + rowsJSON + `]}}}`
	}

	t.Run("surrogate resync matches encoding/json", func(t *testing.T) {
		const fffd = "\xef\xbf\xbd"
		cases := []struct {
			name    string
			segJSON string
			wantSeg string
			wantErr bool
		}{
			{name: "lone high before valid surrogate pair", segJSON: `"\uD800\uD83D\uDE00"`, wantSeg: fffd + "😀"},
			{name: "two lone highs before valid surrogate pair", segJSON: `"\uD800\uD801\uD83D\uDE00"`, wantSeg: fffd + fffd + "😀"},
			{name: "lone high before newline escape", segJSON: `"\uD800\n"`, wantSeg: fffd + "\n"},
			{name: "lone high before escaped quote", segJSON: `"\uD800\""`, wantSeg: fffd + `"`},
			{name: "lone high before escaped backslash", segJSON: `"\uD800\\uDE00"`, wantSeg: fffd + `\uDE00`},
			{name: "lone high before BMP unicode escape", segJSON: `"\uD800\u0041"`, wantSeg: fffd + "A"},
			{name: "lone high before multibyte UTF-8", segJSON: "\"\\uD800\u00e9\"", wantSeg: fffd + "é"},
			{name: "lone high at end of string", segJSON: `"\uD800"`, wantSeg: fffd},
			{name: "two lone highs at end of string", segJSON: `"\uD800\uD801"`, wantSeg: fffd + fffd},
			{name: "lone low before valid surrogate pair", segJSON: `"\uDC00\uD83D\uDE00"`, wantSeg: fffd + "😀"},
			{name: "lone high before invalid escape", segJSON: `"\uD800\x"`, wantErr: true},
			{name: "lone high before raw control byte", segJSON: "\"\\uD800\x01\"", wantErr: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := wrap(`{"segmentId":` + tc.segJSON + `,"generationId":"generation","_additional":{"score":"1.5"}}`)
				wantHits, stdErr := decodeWithStdJSON(raw, false)
				if (stdErr != nil) != tc.wantErr {
					t.Fatalf("encoding/json err = %v, wantErr=%v", stdErr, tc.wantErr)
				}
				for _, oneByte := range []bool{false, true} {
					gotHits, err := runStreaming(raw, false, oneByte)
					if (err != nil) != tc.wantErr {
						t.Fatalf("oneByte=%v err = %v, wantErr=%v", oneByte, err, tc.wantErr)
					}
					if tc.wantErr {
						continue
					}
					if len(gotHits) != 1 || gotHits[0].SegmentID != tc.wantSeg || gotHits[0].SegmentID != wantHits[0].SegmentID {
						t.Fatalf("oneByte=%v seg = %q (% x), std=%q, want=%q",
							oneByte, gotHits[0].SegmentID, []byte(gotHits[0].SegmentID), wantHits[0].SegmentID, tc.wantSeg)
					}
				}
			})
		}
	})

	t.Run("null fields match encoding/json semantics", func(t *testing.T) {
		cases := []struct {
			name  string
			row   string
			dense bool
		}{
			{
				name:  "score null clears prior score pointer",
				row:   `{"segmentId":"s1","generationId":"g1","_additional":{"score":"1.5","score":null}}`,
				dense: false,
			},
			{
				name:  "distance null clears prior distance pointer",
				row:   `{"segmentId":"s1","generationId":"g1","_additional":{"distance":0.25,"distance":null}}`,
				dense: true,
			},
			{
				name:  "distance null falls back to remaining score in dense mode",
				row:   `{"segmentId":"s1","generationId":"g1","_additional":{"score":"0.8","distance":0.25,"distance":null}}`,
				dense: true,
			},
			{
				name:  "additional null is no-op on non-pointer struct (lexical)",
				row:   `{"segmentId":"s1","generationId":"g1","_additional":{"score":"1.5","distance":0.25},"_additional":null}`,
				dense: false,
			},
			{
				name:  "additional null is no-op on non-pointer struct (dense)",
				row:   `{"segmentId":"s1","generationId":"g1","_additional":{"score":"1.5","distance":0.25},"_additional":null}`,
				dense: true,
			},
			{
				name:  "null score alongside valid distance",
				row:   `{"segmentId":"s1","generationId":"g1","_additional":{"score":null,"distance":0.25}}`,
				dense: true,
			},
			{
				name:  "null string fields do not overwrite prior string values",
				row:   `{"segmentId":"s1","segmentId":null,"generationId":"g1","generationId":null,"_additional":{"score":"2.0"}}`,
				dense: false,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := wrap(tc.row)
				wantHits, stdErr := decodeWithStdJSON(raw, tc.dense)
				if stdErr != nil {
					t.Fatalf("encoding/json failed: %v", stdErr)
				}
				for _, oneByte := range []bool{false, true} {
					gotHits, err := runStreaming(raw, tc.dense, oneByte)
					if err != nil {
						t.Fatalf("oneByte=%v streaming failed: %v", oneByte, err)
					}
					if len(gotHits) != len(wantHits) {
						t.Fatalf("oneByte=%v len=%d, want %d", oneByte, len(gotHits), len(wantHits))
					}
					if gotHits[0] != wantHits[0] {
						t.Fatalf("oneByte=%v got %+v, want encoding/json %+v", oneByte, gotHits[0], wantHits[0])
					}
				}
			})
		}

		// passageText null after valid string must preserve passageText during grouped selection.
		transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
			switch {
			case strings.Contains(query, "bm25:"):
				return itemSearchResponse([]itemSearchRow{{Version: "v1", Score: "2.0"}}), nil
			case strings.Contains(query, "passageText"):
				return []byte(`{"data":{"Get":{"ItemSearch":[` +
					`{"segmentId":"aaa-plain","generationId":"generation","itemKind":"segment","versionId":"v1","versionId":null,"passageText":"other text"},` +
					`{"segmentId":"zzz-match","generationId":"generation","itemKind":"segment","versionId":"v1","passageText":"harbour ferries","passageText":null}` +
					`]}}}`), nil
			default:
				return itemSearchResponse([]itemSearchRow{
					{Segment: "aaa-plain", Version: "v1"},
					{Segment: "zzz-match", Version: "v1"},
				}), nil
			}
		})
		hits, err := runItemSearch(t.Context(), transport, retrieval.Request{
			Query: "harbour ferries", Mode: "lexical", GroupBy: "record", K: 5,
		})
		if err != nil || len(hits) != 1 || hits[0].SegmentID != "zzz-match" {
			t.Fatalf("passageText null preservation: hits=%+v err=%v, want zzz-match", hits, err)
		}
	})

	t.Run("strict RFC-8259 number validation matches encoding/json", func(t *testing.T) {
		cases := []struct {
			name    string
			raw     string
			dense   bool
			wantErr bool
		}{
			{name: "valid zero", raw: wrap(`{"segmentId":"s","generationId":"g","ignored":0,"_additional":{"score":"1"}}`)},
			{name: "valid negative zero", raw: wrap(`{"segmentId":"s","generationId":"g","ignored":-0,"_additional":{"score":"1"}}`)},
			{name: "valid decimals and exponents", raw: wrap(`{"segmentId":"s","generationId":"g","ignored":[0.0,-0.0,42,-123.45e-6,1e+10,1E0,1e999],"_additional":{"score":"1"}}`)},
			{name: "reject leading zero 01", raw: wrap(`{"segmentId":"s","ignored":01}`), wantErr: true},
			{name: "reject negative leading zero -01", raw: wrap(`{"segmentId":"s","ignored":-01}`), wantErr: true},
			{name: "reject double zero 00", raw: wrap(`{"segmentId":"s","ignored":00}`), wantErr: true},
			{name: "reject trailing dot 1.", raw: wrap(`{"segmentId":"s","ignored":1.}`), wantErr: true},
			{name: "reject negative trailing dot -1.", raw: wrap(`{"segmentId":"s","ignored":-1.}`), wantErr: true},
			{name: "reject zero trailing dot 0.", raw: wrap(`{"segmentId":"s","ignored":0.}`), wantErr: true},
			{name: "reject dot before exponent 1.e5", raw: wrap(`{"segmentId":"s","ignored":1.e5}`), wantErr: true},
			{name: "reject leading dot -.5", raw: wrap(`{"segmentId":"s","ignored":-.5}`), wantErr: true},
			{name: "reject leading dot .5", raw: wrap(`{"segmentId":"s","ignored":.5}`), wantErr: true},
			{name: "reject leading plus +1", raw: wrap(`{"segmentId":"s","ignored":+1}`), wantErr: true},
			{name: "reject bare exponent 1e", raw: wrap(`{"segmentId":"s","ignored":1e}`), wantErr: true},
			{name: "reject signed empty exponent 1e+", raw: wrap(`{"segmentId":"s","ignored":1e+}`), wantErr: true},
			{name: "reject signed empty exponent 1e-", raw: wrap(`{"segmentId":"s","ignored":1e-}`), wantErr: true},
			{name: "reject bare minus -", raw: wrap(`{"segmentId":"s","ignored":-}`), wantErr: true},
			{name: "reject double dot 1.2.3", raw: wrap(`{"segmentId":"s","ignored":1.2.3}`), wantErr: true},
			{name: "reject double exponent 1e1e1", raw: wrap(`{"segmentId":"s","ignored":1e1e1}`), wantErr: true},
			{name: "reject trailing garbage 123abc", raw: wrap(`{"segmentId":"s","ignored":123abc}`), wantErr: true},
			{name: "reject hex literal 0x10", raw: wrap(`{"segmentId":"s","ignored":0x10}`), wantErr: true},
			{name: "reject malformed distance 01", raw: wrap(`{"segmentId":"s","_additional":{"distance":01}}`), dense: true, wantErr: true},
			{name: "reject malformed distance 1.", raw: wrap(`{"segmentId":"s","_additional":{"distance":1.}}`), dense: true, wantErr: true},
			{name: "reject malformed distance -.5", raw: wrap(`{"segmentId":"s","_additional":{"distance":-.5}}`), dense: true, wantErr: true},
			{name: "reject overflow distance 1e999", raw: wrap(`{"segmentId":"s","_additional":{"distance":1e999}}`), dense: true, wantErr: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, stdErr := decodeWithStdJSON(tc.raw, tc.dense)
				if (stdErr != nil) != tc.wantErr {
					t.Fatalf("encoding/json err = %v, wantErr=%v", stdErr, tc.wantErr)
				}
				for _, oneByte := range []bool{false, true} {
					_, err := runStreaming(tc.raw, tc.dense, oneByte)
					if (err != nil) != tc.wantErr {
						t.Fatalf("oneByte=%v err = %v, wantErr=%v", oneByte, err, tc.wantErr)
					}
				}
			})
		}
	})
}

func TestItemDenseUnfilteredMultiTenantOmitsWhereAndMetadataSchemaCheck(t *testing.T) {
	var graphqlQueries []string
	var schemaGets int
	var metadataPropPosts int
	store := weaviate.New("http://index.invalid")
	g := content.Generation{
		ID:                    "gen-v5",
		Collection:            weaviate.InitialCollection,
		SpaceID:               "space",
		ItemKeywordsProjected: true,
		SpacesProjected:       true,
		MetadataProjected:     true,
		Spaces: []content.GenerationSpace{
			{ID: "space", Role: content.SpaceServed, OwnerPluginID: "text.embed"},
		},
		Fields: []corpus.Field{
			{Name: "body", PartRole: "body", Type: "string", Roles: []string{"search"}},
			{Name: "metadata.language", Type: "string", Roles: []string{"filter"}},
		},
	}
	vecName := store.VectorName(g, "space")
	evalVecName := store.VectorName(g, "eval")
	store.Client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/graphql" {
			var req struct{ Query string }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			graphqlQueries = append(graphqlQueries, req.Query)
			d := 0.1
			body, _ := json.Marshal(map[string]any{
				"data": map[string]any{
					"Get": map[string]any{
						weaviate.InitialCollection: []map[string]any{{
							"segmentId":    "seg-1",
							"generationId": "gen-v5",
							"versionId":    "ver-1",
							"_additional":  map[string]any{"distance": d},
						}},
					},
				},
			})
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/schema/") && strings.HasSuffix(r.URL.Path, "/properties") {
			var prop struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&prop); err != nil {
				return nil, err
			}
			if strings.HasPrefix(prop.Name, "m_") {
				metadataPropPosts++
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		}
		if strings.HasPrefix(r.URL.Path, "/v1/schema/") {
			schemaGets++
			// Return collection schema containing the target vectors and item fields
			// without metadata properties so ensureMetadata must POST when filtered.
			body := []byte(`{"class":"` + weaviate.InitialCollection + `","properties":[{"name":"itemKind"},{"name":"recordId"},{"name":"embeddingRevision"},{"name":"passageText"}],"vectorConfig":{"` + vecName + `":{},"`)
			body = append(body, []byte(evalVecName+`":{}}}`)...)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
		}
		if strings.Contains(r.URL.Path, "/tenants") {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`[]`)), Request: r}, nil
		}
		return nil, fmt.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
	})
	routes := []retrieval.Route{{CorpusID: "corpus", Generation: g}}
	scope := corpus.Scope{Organization: "organization"}

	hits, err := store.Search(t.Context(), routes, scope, retrieval.Request{
		Query: "harbour", Mode: "semantic", Space: "space", Vector: []float32{1, 0}, GroupBy: "record", Limit: 50, K: 62,
	})
	if err != nil {
		t.Fatalf("unfiltered multi-tenant semantic search failed: %v", err)
	}
	if len(hits) != 1 || hits[0].SegmentID != "seg-1" {
		t.Fatalf("hits = %+v, want seg-1", hits)
	}
	if len(graphqlQueries) != 1 {
		t.Fatalf("expected 1 GraphQL query, got %d: %v", len(graphqlQueries), graphqlQueries)
	}
	q := graphqlQueries[0]
	if strings.Contains(q, "where:") {
		t.Fatalf("unfiltered V5 multi-tenant nearVector must omit where clause for pure HNSW, got: %s", q)
	}
	if strings.Contains(q, "itemKind") || strings.Contains(q, "NotEqual") || strings.Contains(q, "projectionPlugin") {
		t.Fatalf("unfiltered V5 multi-tenant nearVector leaked filter clause: %s", q)
	}
	if !strings.Contains(q, "limit:124") {
		t.Fatalf("grouped dense query should start at min(maxDepth, 2*limit)=124, got: %s", q)
	}
	if metadataPropPosts != 0 {
		t.Fatalf("unfiltered search must not reconcile metadata properties, got %d POSTs", metadataPropPosts)
	}
	// Repeat the same unfiltered search: schema must not be re-fetched by ensureMetadata.
	hitsBefore := schemaGets
	if _, err := store.Search(t.Context(), routes, scope, retrieval.Request{
		Query: "harbour", Mode: "semantic", Space: "space", Vector: []float32{1, 0}, GroupBy: "record", Limit: 50, K: 62,
	}); err != nil {
		t.Fatalf("second unfiltered search failed: %v", err)
	}
	if schemaGets != hitsBefore || metadataPropPosts != 0 {
		t.Fatalf("unfiltered search unexpectedly hit schema (gets=%d, posts=%d)", schemaGets-hitsBefore, metadataPropPosts)
	}

	// A metadata-filtered search must exercise ensureMetadata and reconcile missing properties.
	graphqlQueries = nil
	if _, err := store.Search(t.Context(), routes, scope, retrieval.Request{
		Query: "harbour", Mode: "semantic", Space: "space", Vector: []float32{1, 0}, GroupBy: "record", Limit: 50, K: 62,
		Metadata: []corpus.MetadataFilter{{Field: "metadata.language", AnyOf: []any{"en"}}},
	}); err != nil {
		t.Fatalf("metadata-filtered semantic search failed: %v", err)
	}
	if metadataPropPosts == 0 {
		t.Fatal("metadata-filtered search must reconcile missing metadata schema properties via ensureMetadata")
	}
	if len(graphqlQueries) != 1 || !strings.Contains(graphqlQueries[0], "where:") || !strings.Contains(graphqlQueries[0], `"m_`) {
		t.Fatalf("metadata-filtered query missing metadata where clause: %v", graphqlQueries)
	}

	// Adding an evaluation space must restore projectionPlugin owner filtering.
	gWithEval := g
	gWithEval.Spaces = append(append([]content.GenerationSpace(nil), g.Spaces...), content.GenerationSpace{
		ID: "eval", Role: content.SpaceEvaluation, OwnerPluginID: "trial.embed",
	})
	graphqlQueries = nil
	if _, err := store.Search(t.Context(), []retrieval.Route{{CorpusID: "corpus", Generation: gWithEval}}, scope, retrieval.Request{
		Query: "harbour", Mode: "semantic", Space: "space", Vector: []float32{1, 0}, GroupBy: "record", Limit: 50, K: 62,
	}); err != nil {
		t.Fatalf("eval-space search failed: %v", err)
	}
	if len(graphqlQueries) != 1 || !strings.Contains(graphqlQueries[0], "projectionPlugin") {
		t.Fatalf("generation with evaluation space must keep projectionPlugin filter, got: %v", graphqlQueries)
	}
	if strings.Contains(graphqlQueries[0], "itemKind") {
		t.Fatalf("nearVector with evaluation space must still omit itemKind OR filter, got: %s", graphqlQueries[0])
	}
}

// Item keyword search carries the request's keyword match on every BM25
// branch it sends (raw and analyzed), as the GraphQL search operator when
// gRPC is not configured; without a match the query has no operator.
func TestItemSearchSendsKeywordMatchOnEveryBM25Branch(t *testing.T) {
	for _, c := range []struct {
		name  string
		match *retrieval.KeywordMatch
		want  string
	}{
		{name: "default", match: nil, want: ""},
		{name: "and", match: &retrieval.KeywordMatch{Operator: retrieval.KeywordOperatorAnd}, want: `searchOperator:{operator:And}`},
		{name: "or with minimum", match: &retrieval.KeywordMatch{Operator: retrieval.KeywordOperatorOr, MinimumOrTokensMatch: 2}, want: `searchOperator:{operator:Or,minimumOrTokensMatch:2}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var bm25 []string
			transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
				if strings.Contains(query, "bm25:") {
					mu.Lock()
					bm25 = append(bm25, query)
					mu.Unlock()
				}
				return itemSearchResponse(nil), nil
			})
			if _, err := runItemSearch(t.Context(), transport, retrieval.Request{
				Query: "harbour ferry timetable", Mode: "lexical", GroupBy: "record", K: 10, KeywordMatch: c.match,
			}); err != nil {
				t.Fatal(err)
			}
			if len(bm25) == 0 {
				t.Fatal("item search sent no BM25 query")
			}
			for _, query := range bm25 {
				if c.want == "" && strings.Contains(query, "searchOperator") {
					t.Fatalf("default BM25 query carries an operator: %s", query)
				}
				if c.want != "" && !strings.Contains(query, c.want) {
					t.Fatalf("BM25 query lacks %s: %s", c.want, query)
				}
			}
		})
	}
}

// Compare the provider's one-hit groups with the ungrouped GraphQL scan and
// Go deduplication on the same index, including the dense scores used by fusion.
func TestGroupedDenseRankingMatchesPassageRanking(t *testing.T) {
	f := newAttachFixture(t)
	g := f.gen
	g.ItemKeywordsProjected, g.MetadataProjected = true, true
	g.Fields = []corpus.Field{{Name: "rating", SourcePointer: "/provenance/rating", Type: "number", Roles: []string{"filter"}}}
	var embeddings []content.EmbeddingData
	for i, rating := range []float64{-1.5, 0, 0.5} {
		id := fmt.Sprintf("item-%d", i)
		text := "coastal bulletin"
		if i == 1 {
			text = "harbour bulletin"
		}
		seg := f.segmentation(id, text)
		seg.Segments = append(seg.Segments, content.Segment{ID: id + "-tail", PartKey: "body", Text: "harbour conditions"})
		v := content.Version{
			ID: seg.VersionID, RecordID: "record-" + id, Provenance: map[string]any{"rating": rating},
			Manifest: content.Manifest{Parts: []content.Part{
				{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: text}},
			}},
		}
		if err := f.store.Publish(f.ctx, g, f.org, f.corpusID, "feed", v, seg); err != nil {
			t.Fatal(err)
		}
		for j, p := range seg.Segments {
			vector := make([]float32, 384)
			vector[0], vector[1] = 1, float32(2*i+j+1)/4
			embeddings = append(embeddings, f.embedding(g, p.ID, vector))
		}
	}
	if err := f.store.PublishEmbeddings(f.ctx, g, f.org, embeddings); err != nil {
		t.Fatal(err)
	}

	res, err := f.store.Client.Get(f.url + "/v1/schema/" + g.Collection)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var schema struct {
		Properties []struct {
			DataType          []string
			IndexRangeFilters bool
		}
	}
	if err := json.NewDecoder(res.Body).Decode(&schema); err != nil {
		t.Fatal(err)
	}
	foundRangeIndex := false
	for _, prop := range schema.Properties {
		if len(prop.DataType) == 1 && prop.DataType[0] == "number" && prop.IndexRangeFilters {
			foundRangeIndex = true
		}
	}
	if !foundRangeIndex {
		t.Fatal("new number metadata property has no range index")
	}

	rest := weaviate.New(f.url, f.apiKey)
	t.Cleanup(rest.Close)
	routes := []retrieval.Route{{CorpusID: f.corpusID, Generation: g}}
	scope := corpus.Scope{Organization: f.org}
	lower, upper := -1.5, 0.0
	queryVector := make([]float32, 384)
	queryVector[0] = 1
	for _, mode := range []string{"semantic", "hybrid"} {
		q := retrieval.Request{
			Query: "harbour", Mode: mode, Vector: queryVector, GroupBy: "record", K: 32,
			Metadata: []corpus.MetadataFilter{{Field: "rating", NumberRange: &corpus.NumberRange{Gte: &lower, Lte: &upper}}},
		}
		if mode == "hybrid" {
			q.Hybrid = &retrieval.HybridOptions{Alpha: 0.25, Fusion: retrieval.FusionRelativeScore}
		}
		want, err := rest.Search(f.ctx, routes, scope, q)
		if err != nil {
			t.Fatalf("%s passage search: %v", mode, err)
		}
		got, err := f.store.Search(f.ctx, routes, scope, q)
		if err != nil {
			t.Fatalf("%s grouped search: %v", mode, err)
		}
		if len(got) != 2 || len(want) != 2 {
			t.Fatalf("%s candidates = %v, passage search = %v, want both numeric endpoints and no higher rating", mode, got, want)
		}
		for i := range want {
			if got[i].SegmentID != want[i].SegmentID || got[i].VersionID != want[i].VersionID || math.Abs(got[i].Score-want[i].Score) > 1e-6 {
				t.Errorf("%s rank %d: grouped %+v, passage %+v", mode, i, got[i], want[i])
			}
		}
		first := "version-item-0"
		if mode == "hybrid" {
			first = "version-item-1" // The lexical match outranks the closer vector.
		}
		if got[0].VersionID != first {
			t.Errorf("%s winners = %v, want %s to rank first", mode, got, first)
		}
	}
}
