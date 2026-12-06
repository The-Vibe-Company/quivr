package weaviate_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func TestMixedDisplayProjectionReplay(t *testing.T) {
	f := newAttachFixture(t)
	g := f.gen
	g.ItemKeywordsProjected = true
	do := func(method, path string, body any, status int) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(f.ctx, method, f.url+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if f.apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+f.apiKey)
		}
		res, err := f.store.Client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
			t.Fatalf("%s %s: status %d, want %d: %s", method, path, res.StatusCode, status, body)
		}
	}
	do(http.MethodPost, "/v1/schema/"+g.Collection+"/properties", map[string]any{
		"name": "displayPayload", "dataType": []string{"text"}, "indexFilterable": false, "indexSearchable": false,
	}, http.StatusOK)
	const text = "Harbour inspection documents describe repairs to ferry docks."
	var docs []retrieval.DocumentProjection
	for _, name := range []string{"legacy", "compact"} {
		seg := f.segmentation(name, text)
		v := content.Version{ID: seg.VersionID, RecordID: "record-" + name,
			Manifest: content.Manifest{Parts: []content.Part{
				{Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: text}},
			}},
			Extensions: content.Extensions{content.CommonMetadataNamespace: {Data: map[string]any{"language": "en"}}},
		}
		docs = append(docs, retrieval.DocumentProjection{Namespace: "feed", Version: v, Segmentation: seg})
	}
	publish := func() {
		t.Helper()
		if err := f.store.PublishDocuments(f.ctx, g, f.org, f.corpusID, docs); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	legacy := f.objects(g, "legacy")
	if len(legacy) != 1 {
		t.Fatalf("expected one legacy seed, got %+v", legacy)
	}
	do(http.MethodPatch, "/v1/objects/"+g.Collection+"/"+legacy[0].ID, map[string]any{
		"properties": map[string]any{
			"compactDisplayPayload": nil,
			"displayPayload":        `{"generationId":"generation-attach","versionId":"version-legacy","recordId":"record-legacy","segmentationId":"seg-legacy","segmentId":"legacy","totalPassages":1,"partKey":"body","commonMetadata":{"language":"en"}}`,
		},
	}, http.StatusNoContent)
	before := f.objects(g, "legacy")
	publish()
	if d := docs[0]; f.store.Publish(f.ctx, g, f.org, f.corpusID, d.Namespace, d.Version, d.Segmentation) != nil {
		t.Fatal("per-document publication rejected an immutable legacy display copy")
	}
	if after := f.objects(g, "legacy"); !slices.Equal(before, after) {
		t.Fatalf("legacy replay rewrote the segment: before=%v, after=%v", before, after)
	}
	hits, err := f.store.Search(f.ctx, []retrieval.Route{{CorpusID: f.corpusID, Generation: g}},
		corpus.Scope{Organization: f.org}, retrieval.Request{Query: "harbour inspection", Mode: "lexical", GroupBy: "record", K: 2})
	if err != nil || len(hits) != 2 {
		t.Fatalf("mixed legacy/compact search returned %d hits: %v", len(hits), err)
	}
	seen := map[string]bool{}
	for _, c := range hits {
		d := c.DisplayPayload
		if seen[c.SegmentID] || (c.SegmentID != "legacy" && c.SegmentID != "compact") ||
			d == nil || d.Compact != (c.SegmentID == "compact") ||
			!strings.Contains(string(d.CommonMetadata), `"language":"en"`) || c.Text != text {
			t.Fatalf("could not read %s display: %+v", c.SegmentID, c)
		}
		seen[c.SegmentID] = true
	}
}
