package weaviate

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// Owns Weaviate replay after a writer committed its objects but before the
// catalog write. Compare actual persisted anchors and read the rebuilt index.
func TestPersistedPersonsReplayAndRebuild(t *testing.T) {
	f := newMetadataAttachFixture(t)
	g := f.gen
	g.MetadataProjected, g.ItemKeywordsProjected, g.PersonsProjected = true, true, true
	previous := g
	previous.PersonsProjected = false // Identical route and old writer's field set.
	rebuilt := g
	rebuilt.ID += "-rebuilt"
	const person = "Ada Lovelace"

	catalog := recordedPersonsMetadata{}
	publisher := retrieval.MetadataProjection{Projection: f.store, Metadata: catalog}
	for _, tc := range []struct {
		name  string
		first content.Generation
		batch bool
	}{
		{"previous-direct", previous, false},
		{"previous-batch", previous, true},
		{"current-direct", g, false},
		{"current-batch", g, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seg := f.segmentation(tc.name, "harbour report")
			v := content.Version{ID: seg.VersionID, RecordID: "record-" + tc.name, Manifest: content.Manifest{Parts: []content.Part{{
				Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: seg.Segments[0].Text},
			}}}, Extensions: content.Extensions{"quivr.metadata": {
				SchemaVersion: "1", Data: map[string]any{"persons": []any{person}},
			}}}
			doc := retrieval.DocumentProjection{Namespace: "source", Version: v, Segmentation: seg}
			if tc.batch {
				doc.Embeddings = []content.EmbeddingData{f.embedding(g, seg.Segments[0].ID, metadataUnitVector(1))}
			}
			publish := func(p retrieval.Projection, gen content.Generation) {
				t.Helper()
				var err error
				if tc.batch {
					err = retrieval.PublishDocuments(f.ctx, p, gen, f.org, f.corpusID, []retrieval.DocumentProjection{doc})
				} else {
					err = p.Publish(f.ctx, gen, f.org, f.corpusID, doc.Namespace, v, seg)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			snapshot := func(gen content.Generation) map[string]storedObject {
				t.Helper()
				ctx, err := versionContext(f.ctx, gen, f.org, f.corpusID, v.ID)
				if err != nil {
					t.Fatal(err)
				}
				plan, err := f.store.planDocument(gen, f.org, f.corpusID, doc)
				if err != nil {
					t.Fatal(err)
				}
				found := make(map[string]storedObject, len(plan.objects))
				for _, expected := range plan.objects {
					object, exists, err := f.store.object(ctx, gen.Collection, expected.ID)
					if err != nil || !exists {
						t.Fatalf("stored object %s exists = %v, err = %v", expected.ID, exists, err)
					}
					found[expected.ID] = object
				}
				return found
			}
			publish(f.store, tc.first) // No catalog or canonical coverage yet.
			before := snapshot(tc.first)
			publish(publisher, g)
			if after := snapshot(g); !reflect.DeepEqual(before, after) {
				t.Fatalf("retry changed stored objects for %s", v.ID)
			}
			values := catalog[g.ID+"/"+v.ID]
			_, marker := values[content.CatalogMarkerKey]
			_, indexed := values[corpus.PersonsField]
			if values == nil || marker != tc.first.PersonsProjected || indexed != marker {
				t.Fatalf("retry catalog for %s: %v, want complete = %v", v.ID, values, tc.first.PersonsProjected)
			}

			publish(publisher, rebuilt)
			values = catalog[rebuilt.ID+"/"+v.ID]
			if values[content.CatalogMarkerKey] == nil || !reflect.DeepEqual(values[corpus.PersonsField], []string{person}) {
				t.Fatalf("rebuilt catalog for %s: %v", v.ID, values)
			}
			for id, object := range snapshot(rebuilt) {
				if !sameMetadata(object.Properties[personsProperty], []string{metadataString(person)}) {
					t.Fatalf("rebuilt object %s is missing its indexed person", id)
				}
			}
		})
	}
	checkSearch := func(gen content.Generation, filter []corpus.MetadataFilter, want ...string) {
		t.Helper()
		routes := []retrieval.Route{{CorpusID: f.corpusID, Generation: gen}}
		scope := corpus.Scope{Organization: f.org, Corpora: []string{"*"}}
		hits, err := f.store.Search(f.ctx, routes, scope, retrieval.Request{Query: "harbour", Mode: "lexical", Metadata: filter})
		if err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]int)
		for _, hit := range hits {
			seen[hit.SegmentID]++
		}
		if len(seen) != len(want) {
			t.Fatalf("search in %s returned %v, want %v", gen.ID, seen, want)
		}
		for _, id := range want {
			if seen[id] != 1 {
				t.Fatalf("search in %s returned %v, want exactly one %s", gen.ID, seen, id)
			}
		}
	}
	all := []string{"previous-direct", "previous-batch", "current-direct", "current-batch"}
	checkSearch(g, nil, all...)
	checkSearch(rebuilt, []corpus.MetadataFilter{{Field: corpus.PersonsField, AnyOf: []any{person}}}, all...)

	t.Run("native-tenant-mixed-enrichment", func(t *testing.T) {
		native := g
		native.Collection, native.ID = InitialCollection, f.gen.Collection+"-native"
		if err := f.store.Bootstrap(f.ctx, native.Collection); err != nil {
			t.Fatal(err)
		}
		if err := f.store.EnsureGeneration(f.ctx, native.Collection, f.org, f.corpusID, native.ID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := f.store.PurgeGeneration(f.ctx, native.Collection, f.org, f.corpusID, native.ID); err != nil {
				t.Errorf("delete fixture tenant: %v", err)
			}
		})
		seg := f.segmentation("native-person", "harbour report")
		v := content.Version{ID: seg.VersionID, RecordID: "record-native-person", Manifest: content.Manifest{Parts: []content.Part{{
			Key: "body", Role: "body", Content: content.Text{Kind: "text", Text: seg.Segments[0].Text},
		}}}, Extensions: content.Extensions{"quivr.metadata": {
			SchemaVersion: "1", Data: map[string]any{"persons": []any{person}},
		}}}
		for _, document := range []struct {
			v   content.Version
			seg content.Segmentation
		}{
			{v, seg},
			{content.Version{ID: "version-nobody", RecordID: "record-nobody"}, f.segmentation("nobody", "aside")},
		} {
			if err := publisher.Publish(f.ctx, native, f.org, f.corpusID, "source", document.v, document.seg); err != nil {
				t.Fatal(err)
			}
		}
		filters := []corpus.MetadataFilter{{Field: corpus.PersonsField, AnyOf: []any{person}}}
		checkSearch(native, filters, "native-person")
		if f.store.grpc == nil {
			// REST enrichment reads the full anchor and preserves added properties.
			return
		}
		previous := native
		previous.PersonsProjected = false
		vector := metadataUnitVector(1)
		embedding := f.embedding(native, seg.Segments[0].ID, vector)
		embedding.Artifact.CorpusID, embedding.Artifact.VersionID = f.corpusID, v.ID
		if err := f.store.PublishEmbeddings(f.ctx, previous, f.org, []content.EmbeddingData{embedding}); err != nil {
			t.Fatal(err)
		}
		ctx, err := versionContext(f.ctx, native, f.org, f.corpusID, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := f.store.projectionRows(ctx, native.Collection, and(equal(itemKind, segmentKind), equal("segmentId", seg.Segments[0].ID)), 2, searchOrder{}, nil, false)
		if err != nil || len(rows) != 1 {
			t.Fatalf("replacement segments = %v, %v", rows, err)
		}
		replacement, found, err := f.store.object(ctx, native.Collection, rows[0].Additional.ID)
		if err != nil || !found || len(replacement.Vectors) == 0 || replacement.Properties[personsCoverageProperty] != nil {
			t.Fatalf("previous gRPC enrichment did not replace the seed with a vector lacking the proof: found=%v, err=%v", found, err)
		}
		if catalog[native.ID+"/"+v.ID][content.CatalogMarkerKey] == nil {
			t.Fatal("catalog proof unexpectedly disappeared with the Weaviate replacement")
		}
		routes := []retrieval.Route{{CorpusID: f.corpusID, Generation: native}}
		scope := corpus.Scope{Organization: f.org, Corpora: []string{"*"}}
		q := retrieval.Request{Query: "harbour", Mode: "semantic", Vector: vector, Metadata: filters}
		if hits, err := f.store.Search(f.ctx, routes, scope, q); !errors.Is(err, retrieval.ErrMetadataFilterUnavailable) || len(hits) != 0 {
			t.Fatalf("person search over incomplete Weaviate objects = %v, %v", hits, err)
		}
		checkSearch(native, nil, "native-person")
	})

}

type recordedPersonsMetadata map[string]map[string]any

func (m recordedPersonsMetadata) SaveProjectionMetadata(_ context.Context, _, versionID, generationID string, values map[string]any) error {
	m[generationID+"/"+versionID] = values
	return nil
}
